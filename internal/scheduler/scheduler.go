/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package scheduler implements the Packing Scheduler: it bin-packs ModelDeployments onto GPU
// nodes by VRAM footprint and enforces the tenancy/isolation matrix at
// placement time. It is in-memory (rebuilt from cluster state after a
// restart) and operates purely on declared node capacity, not live
// driver/nvidia-smi queries.
//
// Enforcement here is defense in depth alongside the admission webhook:
// the scheduler must independently reject any placement that would violate
// the tenancy/isolation matrix, not merely trust that the webhook already
// did.
package scheduler

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/prometheus/client_golang/prometheus"

	amphorav1beta1 "github.com/amphoralabs/amphora/api/v1beta1"
)

// PackingMode is the GPU-sharing mechanism a placement was assigned.
type PackingMode string

const (
	// PackingModeMIG assigns a hardware-isolated MIG slice (VRAM + fault
	// isolation). Required for RegulatedMultiTenant.
	PackingModeMIG PackingMode = "MIG"
	// PackingModeTimeSlice assigns a logical time-sliced share. No
	// guaranteed VRAM/fault isolation; only permitted for SingleTenant/
	// TrustedMultiTenant.
	PackingModeTimeSlice PackingMode = "TimeSlice"
	// PackingModeDedicated keeps the whole node, every GPU of it, from other
	// models; only valid for SingleTenant.
	PackingModeDedicated PackingMode = "Dedicated"

	metricsNamespace = "amphora"
	metricsSubsystem = "scheduler"
)

// Sentinel errors returned by Scheduler methods. Callers should match on
// these with errors.Is rather than string comparison.
var (
	// ErrInvalidRequest is returned for malformed PlacementRequests.
	ErrInvalidRequest = errors.New("scheduler: invalid placement request")
	// ErrTenancyViolation is returned when a request's TenancyClass and
	// RequestedMode combination violates the isolation matrix.
	ErrTenancyViolation = errors.New("scheduler: placement violates tenancy isolation matrix")
	// ErrNoCapacity is returned when no registered node can satisfy the
	// request (VRAM, MIG capability, colocation limits, or trust-boundary
	// compatibility with a node's existing tenants).
	ErrNoCapacity = errors.New("scheduler: no node has capacity for this placement")
	// ErrAlreadyPlaced is returned by Place when the model already has an
	// active placement with a different TenancyClass than requested (the
	// CRD's tenancyClass field is immutable post-creation, so this should
	// only occur on a caller bug — e.g. skipping Release after a delete).
	ErrAlreadyPlaced = errors.New("scheduler: model already placed under a different tenancy class")
	// ErrResidencyViolation is returned by Place when the model's existing
	// placement sits on a node outside the request's AllowedRegions (the
	// spec's allowedRegions changed, or the node was relabeled, after
	// placement). The caller must evict and re-place; the scheduler never
	// leaves a regulated workload outside its declared regions.
	ErrResidencyViolation = errors.New("scheduler: existing placement violates residency constraint")
	// ErrRestoreConflict is returned by Restore when a placement observed in
	// the cluster cannot be recorded as-is: the node no longer satisfies the
	// request's tenancy, region, or capacity constraints (e.g. another
	// workload now occupies a node a SingleTenant pod was found on).
	ErrRestoreConflict = errors.New("scheduler: observed placement conflicts with current constraints")
	// ErrNodeExists is returned by RegisterNode for a duplicate node ID.
	ErrNodeExists = errors.New("scheduler: node already registered")
	// ErrNodeNotFound is returned when referencing an unregistered node ID.
	ErrNodeNotFound = errors.New("scheduler: node not found")
)

// NodeSpec describes a GPU node's static capacity, as declared by whatever
// inventories cluster nodes (a real implementation would source this from
// node labels/annotations; the PoC takes it directly).
type NodeSpec struct {
	// ID uniquely identifies the node (e.g. Kubernetes node name).
	ID string
	// TotalVRAMMB is the VRAM capacity of all the node's GPUs together, in MiB.
	TotalVRAMMB int64
	// GPUs is how many GPUs the node has, taken to be of equal size. Zero means
	// one. With more than one, a model must fit on a single GPU, or take whole
	// ones (see gpus.go).
	GPUs int
	// GPUDevices is how many nvidia.com/gpu the node has for placements: what it
	// offers minus what pods that are not placements hold. GPUsShared means each
	// of them is a time-sliced share, not a whole GPU. Both count only on a node
	// with more than one GPU.
	GPUDevices int64
	GPUsShared bool
	// MIGCapable indicates the GPU supports MIG (Hopper/Blackwell). Required
	// for any RegulatedMultiTenant placement.
	MIGCapable bool
	// Region is the node's region (the topology.kubernetes.io/region label).
	// A request with AllowedRegions only matches nodes whose Region is listed;
	// a node with an empty Region never matches such a request (fail closed).
	Region string
	// MIGSlices is how many MIG slices the node has for placements, by extended
	// resource name (for example "nvidia.com/mig-1g.10gb"): what it offers minus
	// what pods that are not placements hold. A GPU can offer fewer slices than
	// its memory divided by their size (an 80 GB A100 has seven of 10 GB).
	MIGSlices map[string]int64
	// Occupants are the deployments with a pod on the node, by group (see
	// PlacementRequest.Group). A deployment's placement is released before its
	// pod has stopped; until then the pod may still be answering, so the
	// sharing rules hold for it like for a placement.
	Occupants map[string]amphorav1beta1.TenancyClass
	// Unavailable means the node takes nothing new: it does not answer, or it is
	// cordoned. What is placed there stays placed.
	Unavailable bool
}

// PlacementRequest is a placement ask derived from a ModelDeployment's spec.
type PlacementRequest struct {
	// Model is the model/deployment identifier; used as the placement key.
	Model string
	// TenancyClass gates which packing modes are permissible.
	TenancyClass amphorav1beta1.TenancyClass
	// VRAMMB is the requested VRAM footprint in MiB.
	VRAMMB int64
	// RequestedMode optionally pins the packing mode (derived from GPUFraction:
	// a MIG profile means MIG, "timeslice" means TimeSlice). Empty lets the
	// scheduler pick the mode TenancyClass prefers.
	RequestedMode PackingMode
	// MaxColocatedModels caps how many distinct models may share a node with
	// this one. Zero means no additional constraint beyond node capacity
	// (mirrors the CRD field's unset/omitempty default).
	MaxColocatedModels int32
	// AllowedRegions restricts placement to nodes in these regions (data
	// residency). Empty means no residency constraint.
	AllowedRegions []string
	// Group identifies the deployment the placement belongs to. A
	// deployment's own placements (its serving pod and the candidate of a
	// release) do not exclude each other: they are one tenant and one
	// workload, so SingleTenant exclusivity and MaxColocatedModels count
	// them once. They still need room for both. Empty means Model.
	Group string
	// MIGSlices are the MIG slices the model's pod asks Kubernetes for, by
	// extended resource name. A node must have that many left, besides the
	// memory: the kubelet refuses a pod it has no slice for. Empty means the
	// pod asks for none.
	MIGSlices map[string]int64
	// GPUDevices is how many nvidia.com/gpu the model's pod asks Kubernetes for.
	GPUDevices int64
	// PreferredNodes are chosen before any other node that fits, for
	// example the nodes with an idle pause-pool pod this model could take
	// instead of cold-creating one. Every placement rule still applies to
	// them; another node is chosen only when none of them fits.
	PreferredNodes []string
}

func (r PlacementRequest) group() string {
	if r.Group != "" {
		return r.Group
	}
	return r.Model
}

// Placement is the scheduler's decision for a PlacementRequest.
type Placement struct {
	Model  string
	NodeID string
	Mode   PackingMode
	VRAMMB int64
}

type nodeState struct {
	spec       NodeSpec
	usedVRAMMB int64
	placements map[string]Placement        // model -> placement
	heldSlices map[string]map[string]int64 // model -> MIG slices its placement holds
	onGPUs     map[string]gpuBooking       // model -> its share of the GPUs, on a node with several
}

func newNodeState(spec NodeSpec) *nodeState {
	return &nodeState{spec: spec, placements: map[string]Placement{}, heldSlices: map[string]map[string]int64{},
		onGPUs: map[string]gpuBooking{}}
}

// hasSlicesFor reports whether the node has the MIG slices req's pod asks for.
// On a preferred node the pod takes over an idle one that already holds them.
func (n *nodeState) hasSlicesFor(req PlacementRequest) bool {
	if slices.Contains(req.PreferredNodes, n.spec.ID) {
		return true
	}
	for name, count := range req.MIGSlices {
		free := n.spec.MIGSlices[name]
		for _, held := range n.heldSlices {
			free -= held[name]
		}
		if free < count {
			return false
		}
	}
	return true
}

func (n *nodeState) freeVRAMMB() int64 {
	return n.spec.TotalVRAMMB - n.usedVRAMMB
}

// Scheduler is the single-node Packing Scheduler PoC. It is safe for
// concurrent use.
type Scheduler struct {
	mu sync.Mutex

	nodes map[string]*nodeState
	// tenancyClass tracks the TenancyClass each currently-placed model was
	// placed under, so re-derivation from placements alone doesn't require
	// threading the CRD spec back through.
	tenancyClass map[string]amphorav1beta1.TenancyClass
	// group tracks each placed model's PlacementRequest group.
	group map[string]string

	vramUsedRatio     *prometheus.GaugeVec
	colocatedModels   *prometheus.GaugeVec
	violationsBlocked *prometheus.CounterVec
	// residencyViolations counts existing placements found outside their
	// allowed regions (each triggers an eviction by the caller).
	residencyViolations *prometheus.CounterVec
}

// NewScheduler returns an empty Scheduler. Pass a dedicated
// *prometheus.Registry in tests to avoid collisions with the default global
// registry; reg may be nil to skip metric registration.
func NewScheduler(reg prometheus.Registerer) *Scheduler {
	s := &Scheduler{
		nodes:        make(map[string]*nodeState),
		tenancyClass: make(map[string]amphorav1beta1.TenancyClass),
		group:        make(map[string]string),
		vramUsedRatio: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: metricsNamespace,
			Subsystem: metricsSubsystem,
			Name:      "vram_used_ratio",
			Help:      "Fraction of a node's VRAM currently allocated to placements.",
		}, []string{"node"}),
		colocatedModels: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: metricsNamespace,
			Subsystem: metricsSubsystem,
			Name:      "colocated_models",
			Help:      "Number of distinct models currently placed on a node.",
		}, []string{"node"}),
		violationsBlocked: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: metricsNamespace,
			Subsystem: metricsSubsystem,
			Name:      "tenancy_class_violations_blocked_total",
			Help:      "Placements rejected for violating the tenancy isolation matrix, by tenancy class.",
		}, []string{"tenancy_class"}),
		residencyViolations: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: metricsNamespace,
			Subsystem: metricsSubsystem,
			Name:      "residency_violations_detected_total",
			Help:      "Existing placements found outside their allowedRegions (spec changed or node relabeled), by tenancy class.",
		}, []string{"tenancy_class"}),
	}
	if reg != nil {
		reg.MustRegister(s.vramUsedRatio, s.colocatedModels, s.violationsBlocked, s.residencyViolations)
	}
	return s
}

// RegisterNode adds a node to the scheduler's inventory.
func (s *Scheduler) RegisterNode(spec NodeSpec) error {
	if spec.ID == "" || spec.TotalVRAMMB <= 0 {
		return fmt.Errorf("%w: node ID and TotalVRAMMB are required", ErrInvalidRequest)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.nodes[spec.ID]; exists {
		return fmt.Errorf("%w: %s", ErrNodeExists, spec.ID)
	}
	s.nodes[spec.ID] = newNodeState(spec)
	s.vramUsedRatio.WithLabelValues(spec.ID).Set(0)
	s.colocatedModels.WithLabelValues(spec.ID).Set(0)
	return nil
}

// SyncNode registers spec if the node is unknown, or refreshes its declared
// capacity if already registered (e.g. relabeled). It never evicts existing
// placements: if an update shrinks capacity below what's already allocated,
// the node simply won't accept further placements until it grows back or
// placements are released elsewhere. Intended for callers that periodically
// reconcile node inventory from an external source (e.g. Node labels) and
// want idempotent register-or-update semantics rather than RegisterNode's
// error-on-duplicate behavior.
func (s *Scheduler) SyncNode(spec NodeSpec) error {
	if spec.ID == "" || spec.TotalVRAMMB <= 0 {
		return fmt.Errorf("%w: node ID and TotalVRAMMB are required", ErrInvalidRequest)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n, exists := s.nodes[spec.ID]
	if !exists {
		n = newNodeState(spec)
		s.nodes[spec.ID] = n
	}
	n.spec = spec
	s.updateNodeMetricsLocked(n)
	return nil
}

// RemoveNode deletes a node from the inventory. Any placements on it are
// dropped without being reassigned elsewhere; callers are responsible for
// re-placing affected models.
func (s *Scheduler) RemoveNode(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, ok := s.nodes[id]
	if !ok {
		return fmt.Errorf("%w: %s", ErrNodeNotFound, id)
	}
	for model := range n.placements {
		delete(s.tenancyClass, model)
		delete(s.group, model)
	}
	delete(s.nodes, id)
	s.vramUsedRatio.DeleteLabelValues(id)
	s.colocatedModels.DeleteLabelValues(id)
	return nil
}

// NodeIDs returns the IDs of the nodes in the inventory, in no particular order.
func (s *Scheduler) NodeIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.nodes))
	for id := range s.nodes {
		ids = append(ids, id)
	}
	return ids
}

// Placement returns the current placement for model, if any.
func (s *Scheduler) Placement(model string) (Placement, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, n := range s.nodes {
		if p, ok := n.placements[model]; ok {
			return p, true
		}
	}
	return Placement{}, false
}

// Release frees model's placement, if any, making its VRAM/slice available
// for future placements (e.g. on scale-to-zero or ModelDeployment deletion).
func (s *Scheduler) Release(model string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, n := range s.nodes {
		if p, ok := n.placements[model]; ok {
			n.usedVRAMMB -= p.VRAMMB
			delete(n.heldSlices, model)
			delete(n.onGPUs, model)
			delete(n.placements, model)
			delete(s.tenancyClass, model)
			delete(s.group, model)
			s.updateNodeMetricsLocked(n)
			return
		}
	}
}

// Place assigns req to a node, enforcing the tenancy isolation matrix and
// node capacity. It is idempotent: calling Place again for a model that
// already has an active placement under the same TenancyClass returns the
// existing placement unchanged (the CRD's tenancyClass is immutable, so a
// changed request for an already-placed model indicates a caller bug rather
// than a legitimate update — callers must Release before re-placing under a
// different spec).
func (s *Scheduler) Place(req PlacementRequest) (Placement, error) {
	if err := validateRequest(req); err != nil {
		return Placement{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if existing, ok := s.existingPlacementLocked(req.Model); ok {
		if s.tenancyClass[req.Model] != req.TenancyClass {
			return Placement{}, fmt.Errorf("%w: %s placed as %s, requested %s", ErrAlreadyPlaced, req.Model, s.tenancyClass[req.Model], req.TenancyClass)
		}
		if n, found := s.nodes[existing.NodeID]; found && !regionAllowed(n.spec.Region, req.AllowedRegions) {
			s.residencyViolations.WithLabelValues(string(req.TenancyClass)).Inc()
			return Placement{}, fmt.Errorf("%w: %s is on node %s in region %q, allowed %v",
				ErrResidencyViolation, req.Model, existing.NodeID, n.spec.Region, req.AllowedRegions)
		}
		return existing, nil
	}

	mode, err := resolveMode(req)
	if err != nil {
		s.violationsBlocked.WithLabelValues(string(req.TenancyClass)).Inc()
		return Placement{}, err
	}

	node, err := s.selectNodeLocked(req, mode)
	if err != nil {
		return Placement{}, err
	}

	return s.recordLocked(node, req, mode), nil
}

// recordLocked books req onto node. Caller must hold s.mu.
func (s *Scheduler) recordLocked(node *nodeState, req PlacementRequest, mode PackingMode) Placement {
	p := Placement{Model: req.Model, NodeID: node.spec.ID, Mode: mode, VRAMMB: req.VRAMMB}
	node.placements[req.Model] = p
	node.usedVRAMMB += req.VRAMMB
	node.heldSlices[req.Model] = req.MIGSlices
	node.bookGPUs(req)
	s.tenancyClass[req.Model] = req.TenancyClass
	s.group[req.Model] = req.group()
	s.updateNodeMetricsLocked(node)
	return p
}

// Restore records that req.Model is already running on nodeID, instead of
// choosing a node. The scheduler's state is in memory, so after a controller
// restart it is empty while pods are still running; re-placing them from
// scratch could pick a different node than the one they occupy and let another
// workload (a second SingleTenant, say) be placed beside a live one, breaking
// the isolation guarantees. The observed node is validated against the same
// tenancy, region, and capacity rules as Place; if it no longer satisfies them
// the caller must evict and re-place. It is idempotent for a model that is
// already placed (same checks as Place). MIG slices and single GPUs are booked but
// not checked: the running pod already holds them, and a node offers none for a
// moment when its device plugin restarts, which must not evict what runs there.
func (s *Scheduler) Restore(req PlacementRequest, nodeID string) (Placement, error) {
	if err := validateRequest(req); err != nil {
		return Placement{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if existing, ok := s.existingPlacementLocked(req.Model); ok {
		if existing.NodeID != nodeID {
			return Placement{}, fmt.Errorf("%w: %s is recorded on node %s but observed on %s",
				ErrRestoreConflict, req.Model, existing.NodeID, nodeID)
		}
		return existing, nil
	}

	node, ok := s.nodes[nodeID]
	if !ok {
		return Placement{}, fmt.Errorf("%w: %s", ErrNodeNotFound, nodeID)
	}
	if !regionAllowed(node.spec.Region, req.AllowedRegions) {
		s.residencyViolations.WithLabelValues(string(req.TenancyClass)).Inc()
		return Placement{}, fmt.Errorf("%w: %s is on node %s in region %q, allowed %v",
			ErrResidencyViolation, req.Model, nodeID, node.spec.Region, req.AllowedRegions)
	}
	mode, err := resolveMode(req)
	if err != nil {
		s.violationsBlocked.WithLabelValues(string(req.TenancyClass)).Inc()
		return Placement{}, err
	}
	if !s.compatibleLocked(node, req, mode) || node.freeVRAMMB() < req.VRAMMB {
		return Placement{}, fmt.Errorf("%w: %s on node %s (tenancyClass=%s mode=%s vramMB=%d)",
			ErrRestoreConflict, req.Model, nodeID, req.TenancyClass, mode, req.VRAMMB)
	}
	return s.recordLocked(node, req, mode), nil
}

func (s *Scheduler) existingPlacementLocked(model string) (Placement, bool) {
	for _, n := range s.nodes {
		if p, ok := n.placements[model]; ok {
			return p, true
		}
	}
	return Placement{}, false
}

// ResolvePackingMode reports the concrete PackingMode the isolation
// matrix implies for tenancyClass given a (possibly empty/"unspecified")
// requested mode, or an error if the combination violates the matrix. This
// lets callers that aren't placing a model themselves (e.g. the pause-pod
// pool reconciler validating a PausePool's declared tenancyClass/gpuSlice
// combination) reuse the exact same tenancy-matrix rules Place
// enforces rather than duplicating them, including cases where an
// unspecified request resolves to a concrete mode with capability
// requirements (e.g. RegulatedMultiTenant always resolves to MIG, even from
// an empty request) — callers must use the returned mode, not their input
// mode, for any subsequent capability checks (e.g. node MIG-capability).
func ResolvePackingMode(tenancyClass amphorav1beta1.TenancyClass, requestedMode PackingMode) (PackingMode, error) {
	return resolveMode(PlacementRequest{TenancyClass: tenancyClass, RequestedMode: requestedMode})
}

func validateRequest(req PlacementRequest) error {
	if req.Model == "" || req.VRAMMB <= 0 {
		return fmt.Errorf("%w: model and VRAMMB are required", ErrInvalidRequest)
	}
	switch req.TenancyClass {
	case amphorav1beta1.TenancySingleTenant, amphorav1beta1.TenancyTrustedMultiTenant, amphorav1beta1.TenancyRegulatedMultiTenant:
	default:
		return fmt.Errorf("%w: unknown tenancyClass %q", ErrInvalidRequest, req.TenancyClass)
	}
	switch req.RequestedMode {
	case "", PackingModeMIG, PackingModeTimeSlice, PackingModeDedicated:
	default:
		return fmt.Errorf("%w: unknown requested mode %q", ErrInvalidRequest, req.RequestedMode)
	}
	return nil
}

// resolveMode maps a PlacementRequest to a concrete PackingMode, enforcing
// the tenancy matrix: RegulatedMultiTenant is MIG-only; SingleTenant is always Dedicated
// (its whole node, so the packing mode is moot); TrustedMultiTenant may use
// either MIG or TimeSlice.
func resolveMode(req PlacementRequest) (PackingMode, error) {
	switch req.TenancyClass {
	case amphorav1beta1.TenancySingleTenant:
		// SingleTenant may ask for any packing mode, but always gets its node
		// to itself: sharing within one tenant is not modeled.
		return PackingModeDedicated, nil

	case amphorav1beta1.TenancyRegulatedMultiTenant:
		if req.RequestedMode == PackingModeTimeSlice {
			return "", fmt.Errorf("%w: %s requires MIG, time-slicing has no fault/VRAM isolation", ErrTenancyViolation, req.TenancyClass)
		}
		if req.RequestedMode == PackingModeDedicated {
			return "", fmt.Errorf("%w: %s must not claim a dedicated GPU (defeats multi-tenant packing intent)", ErrTenancyViolation, req.TenancyClass)
		}
		return PackingModeMIG, nil

	case amphorav1beta1.TenancyTrustedMultiTenant:
		if req.RequestedMode == PackingModeDedicated {
			return "", fmt.Errorf("%w: %s must not claim a dedicated GPU (defeats multi-tenant packing intent)", ErrTenancyViolation, req.TenancyClass)
		}
		if req.RequestedMode == "" {
			return PackingModeMIG, nil // prefer hardware isolation when the caller has no preference
		}
		return req.RequestedMode, nil

	default:
		return "", fmt.Errorf("%w: unknown tenancyClass %q", ErrInvalidRequest, req.TenancyClass)
	}
}

// selectNodeLocked finds the best-fit node for req/mode: the compatible node
// with the least remaining free VRAM that still satisfies the request,
// maximizing packing density. Caller must hold s.mu.
func (s *Scheduler) selectNodeLocked(req PlacementRequest, mode PackingMode) (*nodeState, error) {
	var best *nodeState
	for _, n := range s.nodes {
		if n.spec.Unavailable || !s.compatibleLocked(n, req, mode) || !occupantsAllow(n, req) {
			continue
		}
		if n.freeVRAMMB() < req.VRAMMB || !n.hasSlicesFor(req) || !n.hasGPUsFor(req) {
			continue
		}
		if best == nil || betterFit(n, best, req.PreferredNodes) {
			best = n
		}
	}
	if best == nil {
		return nil, fmt.Errorf("%w: %s", ErrNoCapacity, s.explainNoFitLocked(req, mode))
	}
	return best, nil
}

// betterFit reports whether n is a better choice than best: a preferred node
// beats one that is not, then the tighter fit (less free VRAM) wins.
func betterFit(n, best *nodeState, preferred []string) bool {
	nPref, bestPref := slices.Contains(preferred, n.spec.ID), slices.Contains(preferred, best.spec.ID)
	if nPref != bestPref {
		return nPref
	}
	return n.freeVRAMMB() < best.freeVRAMMB()
}

// explainNoFitLocked says, in plain words, why no node can take req: for each
// known GPU node, the first rule it fails, in the order selectNodeLocked
// applies them. It is surfaced on the deployment's status, so it names regions
// and amounts but never another tenant's models. Caller must hold s.mu.
func (s *Scheduler) explainNoFitLocked(req PlacementRequest, mode PackingMode) string {
	if len(s.nodes) == 0 {
		return fmt.Sprintf("no GPU nodes are known (no node carries the GPU memory label); needs %d MB", req.VRAMMB)
	}
	var outside, unavailable, noMIG, shared, stopping, full, noSlice, noGPU int
	seen := map[string]struct{}{}
	for _, n := range s.nodes {
		switch {
		case !regionAllowed(n.spec.Region, req.AllowedRegions):
			outside++
			region := n.spec.Region
			if region == "" {
				region = "unlabelled"
			}
			seen[region] = struct{}{}
		case n.spec.Unavailable:
			unavailable++
		case mode == PackingModeMIG && !n.spec.MIGCapable:
			noMIG++
		case !s.compatibleLocked(n, req, mode):
			shared++
		case !occupantsAllow(n, req):
			stopping++
		case n.freeVRAMMB() < req.VRAMMB:
			full++
		case !n.hasSlicesFor(req):
			noSlice++
		case !n.hasGPUsFor(req):
			noGPU++
		}
	}
	var reasons []string
	if outside > 0 {
		regions := make([]string, 0, len(seen))
		for r := range seen {
			regions = append(regions, r)
		}
		sort.Strings(regions)
		reasons = append(reasons, fmt.Sprintf("%d outside the allowed regions %v (node regions: %s)",
			outside, req.AllowedRegions, strings.Join(regions, ", ")))
	}
	if unavailable > 0 {
		reasons = append(reasons, fmt.Sprintf("%d not ready or cordoned", unavailable))
	}
	if noMIG > 0 {
		reasons = append(reasons, fmt.Sprintf("%d without MIG, which %s requires", noMIG, req.TenancyClass))
	}
	if shared > 0 {
		reasons = append(reasons, fmt.Sprintf(
			"%d where the sharing rules for %s (isolation, co-location limit) rule it out", shared, req.TenancyClass))
	}
	if stopping > 0 {
		reasons = append(reasons, fmt.Sprintf("%d where a model that is still stopping rules it out for now", stopping))
	}
	if full > 0 {
		reasons = append(reasons, fmt.Sprintf("%d without %d MB of free GPU memory", full, req.VRAMMB))
	}
	if noSlice > 0 {
		names := slices.Sorted(maps.Keys(req.MIGSlices))
		reasons = append(reasons, fmt.Sprintf("%d without a free MIG slice (%s)", noSlice, strings.Join(names, ", ")))
	}
	if noGPU > 0 {
		reasons = append(reasons, noGPUReason(noGPU, req))
	}
	return fmt.Sprintf("no GPU node fits (%d known): %s", len(s.nodes), strings.Join(reasons, "; "))
}

// compatibleLocked reports whether node can host req under mode without
// violating the tenancy trust-boundary/isolation rules or MaxColocatedModels.
// Caller must hold s.mu.
func (s *Scheduler) compatibleLocked(n *nodeState, req PlacementRequest, mode PackingMode) bool {
	if !regionAllowed(n.spec.Region, req.AllowedRegions) {
		return false
	}
	if mode == PackingModeMIG && !n.spec.MIGCapable {
		return false
	}

	// Placements of the requester's own group are not "others".
	// MaxColocatedModels counts distinct deployments.
	others := map[string]amphorav1beta1.TenancyClass{}
	for model := range n.placements {
		if s.group[model] != req.group() {
			others[s.group[model]] = s.tenancyClass[model]
		}
	}
	return sharingAllowed(req, others)
}

// occupantsAllow applies the sharing rules to the pods on n, which include
// those of deployments whose placement is already released. Restore does not
// use it: a pod that already runs is not evicted for one that is stopping.
func occupantsAllow(n *nodeState, req PlacementRequest) bool {
	others := maps.Clone(n.spec.Occupants)
	delete(others, req.group())
	return sharingAllowed(req, others)
}

// sharingAllowed reports whether req may run on a node beside others
// (deployment -> tenancy class).
func sharingAllowed(req PlacementRequest, others map[string]amphorav1beta1.TenancyClass) bool {
	existingClasses := make(map[amphorav1beta1.TenancyClass]struct{})
	for _, class := range others {
		existingClasses[class] = struct{}{}
	}
	if len(existingClasses) > 0 {
		// SingleTenant requires exclusive ownership: reject any node that
		// already has placements, and reject placing anything else onto a
		// node already hosting a SingleTenant placement.
		if req.TenancyClass == amphorav1beta1.TenancySingleTenant {
			return false
		}
		if _, hasSingle := existingClasses[amphorav1beta1.TenancySingleTenant]; hasSingle {
			return false
		}
		// RegulatedMultiTenant may only co-locate with other
		// RegulatedMultiTenant placements (never mix trust boundaries with
		// Trusted, even though both would technically fit under MIG).
		_, hasRegulated := existingClasses[amphorav1beta1.TenancyRegulatedMultiTenant]
		_, hasTrusted := existingClasses[amphorav1beta1.TenancyTrustedMultiTenant]
		if req.TenancyClass == amphorav1beta1.TenancyRegulatedMultiTenant && hasTrusted {
			return false
		}
		if req.TenancyClass == amphorav1beta1.TenancyTrustedMultiTenant && hasRegulated {
			return false
		}
	}

	if req.MaxColocatedModels > 0 && int32(len(others)) >= req.MaxColocatedModels {
		return false
	}

	return true
}

// regionAllowed reports whether a node in region satisfies allowed. No
// constraint (empty allowed) admits any node; otherwise the node must carry a
// region label that is listed, so an unlabeled node is never assumed to be
// somewhere acceptable.
func regionAllowed(region string, allowed []string) bool {
	if len(allowed) == 0 {
		return true
	}
	if region == "" {
		return false
	}
	for _, a := range allowed {
		if a == region {
			return true
		}
	}
	return false
}

func (s *Scheduler) updateNodeMetricsLocked(n *nodeState) {
	ratio := 0.0
	if n.spec.TotalVRAMMB > 0 {
		ratio = float64(n.usedVRAMMB) / float64(n.spec.TotalVRAMMB)
	}
	s.vramUsedRatio.WithLabelValues(n.spec.ID).Set(ratio)
	s.colocatedModels.WithLabelValues(n.spec.ID).Set(float64(len(n.placements)))
}
