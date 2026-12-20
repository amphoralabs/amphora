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

package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"sync"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/amphoralabs/amphora/internal/controller"
)

// externalVerdict is what the published declarations say about a model name
// for one tenant.
type externalVerdict int

const (
	// externalNone: no InferencePool declares the name.
	externalNone externalVerdict = iota
	// externalServable: declared only in the tenant's namespace, and every
	// pool there that declares it may be approved.
	externalServable
	// externalRefused: declared in another namespace (a route there could
	// receive the request), in several namespaces, or by a pool of the
	// tenant's that may not be approved.
	externalRefused
)

// ExternalModels holds the manager's published declarations of models
// served by servers Amphora does not run (see controller.ExternalModels).
// Until the first ConfigMap is read it is not ready, and every check that
// depends on it is refused.
type ExternalModels struct {
	mu     sync.RWMutex
	ready  bool
	byName map[string][]controller.ExternalModel
}

// Set replaces the declarations with those in data (the ConfigMap's
// models.json); an empty string means none.
func (x *ExternalModels) Set(data string) error {
	var pub controller.ExternalModels
	if data != "" {
		if err := json.Unmarshal([]byte(data), &pub); err != nil {
			return fmt.Errorf("reading %s: %w", controller.ExternalModelsKey, err)
		}
	}
	byName := map[string][]controller.ExternalModel{}
	for _, d := range pub.Declarations {
		byName[d.Name] = append(byName[d.Name], d)
	}
	x.mu.Lock()
	x.byName, x.ready = byName, true
	x.mu.Unlock()
	return nil
}

// Ready reports whether declarations have been read.
func (x *ExternalModels) Ready() bool {
	x.mu.RLock()
	defer x.mu.RUnlock()
	return x.ready
}

// verdict says whether tenant may be approved for name, and the pools that
// serve it.
func (x *ExternalModels) verdict(tenant, name string) (externalVerdict, []string) {
	x.mu.RLock()
	decls := x.byName[name]
	x.mu.RUnlock()
	if len(decls) == 0 {
		return externalNone, nil
	}
	var pools []string
	for _, d := range decls {
		// A route in another namespace may pick its pool by this name, so
		// the name is refused to everyone but that namespace's tenant, and
		// to all of them when several namespaces declare it.
		if d.Namespace != tenant || !d.Servable {
			return externalRefused, nil
		}
		pools = append(pools, d.Pool)
	}
	slices.Sort(pools)
	return externalServable, slices.Compact(pools)
}

// WatchExternalModels keeps x in step with the ConfigMap the manager writes
// in namespace, and blocks until ctx is done. It reads only that namespace's
// ConfigMaps.
func WatchExternalModels(ctx context.Context, cfg *rest.Config, namespace string, x *ExternalModels,
	logger *slog.Logger) error {
	c, err := cache.New(cfg, cache.Options{
		DefaultNamespaces: map[string]cache.Config{namespace: {}},
		ByObject: map[client.Object]cache.ByObject{&corev1.ConfigMap{}: {
			Field: fields.OneTermEqualSelector("metadata.name", controller.ExternalModelsConfigMap),
		}},
	})
	if err != nil {
		return fmt.Errorf("creating ConfigMap cache: %w", err)
	}
	informer, err := c.GetInformer(ctx, &corev1.ConfigMap{})
	if err != nil {
		return fmt.Errorf("getting ConfigMap informer: %w", err)
	}
	apply := func(obj any) {
		cm, ok := obj.(*corev1.ConfigMap)
		if !ok || cm.Name != controller.ExternalModelsConfigMap {
			return
		}
		if err := x.Set(cm.Data[controller.ExternalModelsKey]); err != nil {
			// Keep the last good declarations; the manager rewrites them.
			logger.Error("ignoring unreadable external model declarations", "error", err.Error())
		}
	}
	registration, err := informer.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		AddFunc:    apply,
		UpdateFunc: func(_, obj any) { apply(obj) },
		// Deleted: nothing is declared, so nothing external is approved.
		DeleteFunc: func(any) { _ = x.Set("") },
	})
	if err != nil {
		return fmt.Errorf("adding event handler: %w", err)
	}
	go func() { _ = c.Start(ctx) }()
	if !c.WaitForCacheSync(ctx) || !toolscache.WaitForCacheSync(ctx.Done(), registration.HasSynced) {
		return fmt.Errorf("ConfigMap cache failed to sync")
	}
	// No ConfigMap yet (the manager has not written one): nothing declared.
	x.mu.Lock()
	if !x.ready {
		x.byName, x.ready = map[string][]controller.ExternalModel{}, true
	}
	x.mu.Unlock()
	logger.Info("following the models of servers Amphora does not run", "configMap",
		namespace+"/"+controller.ExternalModelsConfigMap)
	<-ctx.Done()
	return nil
}
