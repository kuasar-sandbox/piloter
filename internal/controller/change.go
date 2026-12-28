// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/kuasar-sandbox/piloter/api/v1alpha1"
	"github.com/kuasar-sandbox/piloter/internal/render"
)

func routeNamed(p *render.Plan, name string) *obj {
	for _, route := range p.Routes {
		if route.GetName() == name {
			return route
		}
	}
	return nil
}

// Plan against the assigned data generation, which may have been granted
// a permit before the candidate became healthy enough for currentRevision.
func (g *group) planChange(x *obj, w *v1.Worker) (string, map[string]string, error) {
	source := w.Status.CurrentRevision
	if op := w.Status.Update; op != nil {
		source = op.SourceRevision
	}
	if source == "" || w.Status.Update != nil && (w.Status.Update.Committed || w.Status.Update.TargetGranted) {
		source = w.Spec.RevisionName
	}
	old, err := g.forRevision(source)
	if err != nil {
		return "", nil, err
	}
	before, err := render.Build(old.set, w.Spec.Ordinal, old.defaults)
	if err != nil {
		return "", nil, err
	}
	after, err := render.Build(g.set, w.Spec.Ordinal, g.defaults)
	if err != nil {
		return "", nil, err
	}
	normalize(before)
	normalize(after)
	a := map[string]string{"pod": "Keep", "storage": "Keep", "egress": "Keep"}
	for j, role := range []string{"api", "proxy"} {
		svc, route := role+"Service", role+"HTTPRoute"
		prev, next := before.Services[j], after.Services[j]
		a[svc] = "Keep"
		if headless(encode(prev)) != headless(encode(next)) {
			a[svc] = "Replace"
		} else if digest(prev) != digest(next) {
			a[svc] = "Update"
		}
		r1, r2 := routeNamed(before, prev.Name), routeNamed(after, next.Name)
		switch {
		case r1 == nil && r2 != nil:
			a[route] = "Create"
		case r1 != nil && r2 == nil:
			a[route] = "Delete"
		case digest(r1) != digest(r2):
			a[route] = "Update"
		default:
			a[route] = "Keep"
		}
	}
	if g.areas != old.areas {
		a["egress"] = "Reload"
	}
	i := instance{group: g, x: x, w: w}
	different := i.differentImage()
	if w.Status.DataImageDigest == "" {
		from, err := name.NewDigest(old.image)
		if err != nil {
			return "", nil, err
		}
		to, err := name.NewDigest(g.image)
		if err != nil {
			return "", nil, err
		}
		different = from.DigestStr() != to.DigestStr()
	}
	if g.replaceData(old, different) {
		a["storage"], a["pod"] = "Replace", "Replace"
		return "Retire", a, nil
	}
	if g.podHash != old.podHash || source == g.legacyVersion && g.legacyHelper != g.HelperImage {
		a["pod"] = "Replace"
		return "Drain", a, nil
	}
	return "None", a, nil
}

func (g *group) replaceData(old *group, differentImage bool) bool {
	return differentImage || claimDigest(g.set.Spec.VolumeClaimTemplate) != claimDigest(old.set.Spec.VolumeClaimTemplate)
}
