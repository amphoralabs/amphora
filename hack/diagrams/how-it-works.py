#!/usr/bin/env python3
"""Draws docs/images/how-it-works.svg, the README's "How it works" diagram.

The layout is placed by hand (rows: people, Amphora, GPU nodes; proof on the
right) so arrows stay straight and never cross. Edit the labels or positions
below, then run from the repository root:

    python3 hack/diagrams/how-it-works.py

The SVG follows the viewer's light or dark theme (prefers-color-scheme).
"""
import pathlib

W, H = 1230, 640
CH = {"Load": ("#e6261f", "#fff"), "Location": ("#00a05a", "#fff"), "Release": ("#0e1116", "#fff"),
      "Access": ("#ffb400", "#0e1116"), "Connect": ("#0a5cff", "#fff")}
out = []
def add(s): out.append(s)
def text(x, y, s, cls="t", size=14, weight=400, anchor="start"):
    add(f'<text x="{x}" y="{y}" class="{cls}" font-size="{size}" font-weight="{weight}" text-anchor="{anchor}">{s}</text>')
def chip(x, y, name):
    bg, fg = CH[name]; w = 14 + 7.4 * len(name)
    add(f'<rect x="{x}" y="{y}" width="{w:.0f}" height="22" rx="11" fill="{bg}" class="chip-{name}"/>')
    add(f'<text x="{x + w/2:.0f}" y="{y + 15}" font-size="12" font-weight="700" fill="{fg}" text-anchor="middle" class="chiptext-{name}">{name}</text>')
    return x + w + 6
def card(x, y, w, h, title, lines, cls="card", chips=(), top=50, step=19):
    add(f'<rect x="{x}" y="{y}" width="{w}" height="{h}" rx="10" class="{cls}"/>')
    text(x + 16, y + 28, title, size=15, weight=700)
    for i, l in enumerate(lines):
        text(x + 16, y + top + i * step, l, cls="s", size=13)
    cx = x + 16
    for c in chips:
        cx = chip(cx, y + h - 34, c)
def pill(cx, cy, w, title, sub):
    add(f'<rect x="{cx - w/2}" y="{cy - 26}" width="{w}" height="52" rx="26" class="pill"/>')
    text(cx, cy - 4, title, size=14, weight=700, anchor="middle")
    text(cx, cy + 14, sub, cls="s", size=12, anchor="middle")
def arrow(x1, y1, x2, y2, dashed=False):
    d = ' stroke-dasharray="6 5"' if dashed else ""
    add(f'<line x1="{x1}" y1="{y1}" x2="{x2}" y2="{y2}" class="edge"{d} marker-end="url(#ah)"/>')
def label(x, y, lines, anchor="start"):
    for i, l in enumerate(lines):
        text(x, y + i * 16, l, cls="lbl", size=12, anchor=anchor)

add(f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 {W} {H}" role="img" '
    'aria-label="How Amphora works: platform teams deploy through admission webhooks and the controller, '
    'callers go through the proxy, models run on network-locked GPU nodes, and every decision goes to a '
    'signed audit record that amphora-audit verifies." '
    'font-family="-apple-system,BlinkMacSystemFont,&quot;Segoe UI&quot;,&quot;Noto Sans&quot;,Helvetica,Arial,sans-serif">')
add('''<style>
.t{fill:#1f2328}.s{fill:#59636e}.lbl{fill:#59636e}.cap{fill:#59636e;letter-spacing:.08em}
.edge{stroke:#6e7781;stroke-width:1.6;fill:none}.ah{fill:#6e7781}
.pill{fill:#ffffff;stroke:#8c959f;stroke-width:1.4}
.card{fill:#ffffff;stroke:#d0d7de;stroke-width:1.2}
.band-a{fill:#f0f5ff;stroke:#0a5cff;stroke-width:1.4}
.band-g{fill:#f0faf4;stroke:#00a05a;stroke-width:1.6;stroke-dasharray:7 5}
.band-p{fill:#f6f2ff;stroke:#7c3aed;stroke-width:1.4}
.c-test{fill:#fffaeb;stroke:#d99a00;stroke-width:1.4}.c-live{fill:#ecfdf3;stroke:#00a05a;stroke-width:1.4}
.refuse{fill:#cf222e}
@media (prefers-color-scheme: dark){
.t{fill:#e6edf3}.s,.lbl,.cap{fill:#9198a1}
.edge{stroke:#8b949e}.ah{fill:#8b949e}
.pill{fill:#0d1117;stroke:#6e7681}.card{fill:#0d1117;stroke:#3d444d}
.band-a{fill:#0c1a33;stroke:#4c8dff}.band-g{fill:#0b2216;stroke:#2fbf71}.band-p{fill:#1c1433;stroke:#a78bfa}
.c-test{fill:#2a2108;stroke:#d99a00}.c-live{fill:#0b2a18;stroke:#2fbf71}
.refuse{fill:#ff7b72}
.chip-Release{fill:#e6edf3}.chiptext-Release{fill:#0d1117}}
</style>''')
add('<defs><marker id="ah" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse"><path d="M0 0L10 5L0 10z" class="ah"/></marker></defs>')

# columns
cols = [(60, 225), (355, 225), (650, 225)]
cx = [x + w / 2 for x, w in cols]

# row 1: people
pill(cx[0], 50, 230, "Platform team", "deploys models")
pill(700, 50, 200, "Apps and users", "send requests")
pill(1100, 605, 200, "Auditor or customer", "checks the proof")

# row 2: Amphora
add('<rect x="40" y="120" width="850" height="210" rx="16" class="band-a"/>')
text(60, 147, "AMPHORA", cls="cap", size=12, weight=700)
text(875, 147, "Refuses when unsure", cls="refuse", size=12, weight=700, anchor="end")
card(cols[0][0], 160, cols[0][1], 150, "Admission webhooks", ["Refuse unsafe specs and,", "with signing on, unsigned", "or unpinned images"], chips=("Load", "Location"))
card(cols[1][0], 160, cols[1][1], 150, "Controller", ["Places in an allowed region,", "verifies, tests, rolls out"], chips=("Load", "Location", "Release"))
card(cols[2][0], 160, cols[2][1], 150, "Proxy", ["Can verify each caller;", "then only their team's models"], chips=("Access",))

# row 3: GPU nodes
add('<rect x="40" y="410" width="850" height="170" rx="16" class="band-g"/>')
card(cols[0][0], 435, cols[0][1], 95, "Servers you already run", ["vLLM, KServe, … in a", "gated namespace"])
card(cols[1][0], 435, cols[1][1], 95, "New version", ["under test, beside", "the serving one"], cls="c-test")
card(cols[2][0], 435, cols[2][1], 95, "Current version", ["serving traffic"], cls="c-live")
text(60, 560, "GPU NODES IN ALLOWED REGIONS", cls="cap", size=12, weight=700)
chip(650, 546, "Connect")
text(735, 562, "no outbound connections", cls="s", size=12)

# proof column
add('<rect x="995" y="120" width="210" height="430" rx="16" class="band-p"/>')
text(1015, 147, "PROOF", cls="cap", size=12, weight=700)
card(1010, 160, 180, 150, "Audit record", ["signed, hash-chained,", "locked against edits", "(S3 or Azure Blob)"])
card(1010, 435, 180, 95, "amphora-audit", ["verifies the chain,", "writes a report and", "an inventory"], top=48, step=17)

# edges
arrow(cx[0], 76, cx[0], 160); label(cx[0] + 10, 102, ["ModelDeployment, or Pods", "in a gated namespace"])
arrow(700, 76, 700, 160); label(690, 102, ["request with a", "certificate or token"], anchor="end")
arrow(285, 235, 355, 235); label(320, 226, ["admitted"], anchor="middle")
arrow(580, 235, 650, 235); label(615, 207, ["only what", "passed"], anchor="middle")
arrow(cx[0], 310, cx[0], 435); label(cx[0] + 10, 355, ["admitted; model files", "checked before start"])
arrow(cx[1], 310, cx[1], 435); label(cx[1] - 10, 355, ["starts and tests;", "promotes or rolls back"], anchor="end")
arrow(cx[2], 310, cx[2], 435); label(cx[2] + 10, 365, ["routes"])
arrow(690, 310, 590, 435, dashed=True); label(648, 372, ["share during", "a rollout"])
arrow(890, 235, 1010, 235, dashed=True); label(942, 207, ["every decision", "and request"], anchor="middle")
arrow(1100, 310, 1100, 435)
arrow(1100, 530, 1100, 579)
add('</svg>')
dest = pathlib.Path(__file__).resolve().parents[2] / "docs" / "images" / "how-it-works.svg"
dest.write_text("\n".join(out) + "\n")
print(f"wrote {dest}")
