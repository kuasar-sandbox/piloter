// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"strconv"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/kuasar-sandbox/piloter/api/v1alpha1"
	"github.com/kuasar-sandbox/piloter/internal/management"
	"github.com/kuasar-sandbox/piloter/internal/render"
	v "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/json"
)

// Bump when a change to expansion or the controller's injected Pod fields
// changes runtime semantics. Never silently reinterpret an older revision.
const rendererVersion = "v1"

// Keep arbitrary template fields (including literal environment variables)
// and site files in immutable Secrets, never in the public revision index.
type revisionInputs struct {
	Spec                                                v1.WorkerSetSpec
	Defaults                                            render.Defaults
	Helper, Image, SiteConfig, SiteSecret, LegacyHelper string
}

func (g *group) applyDefaults(in *revisionInputs) {
	g.defaults, g.HelperImage, g.legacyHelper = in.Defaults, in.Helper, in.LegacyHelper
	g.siteConfig, g.siteSecret = in.SiteConfig, in.SiteSecret
}

func (g *group) revisionName(version string) string {
	return "pilot-" + string(g.set.UID) + "-" + version
}

// Hash effective behavior, not the spelling of overrides. Expansion is
// deterministic in the ordinal. Explicit fixed hosts/backends are allowed
// only for one replica; preflight still renders every actual ordinal.
func (g *group) fingerprint() error {
	plan, err := render.Build(g.set, 0, g.defaults)
	if err != nil {
		return err
	}
	if _, err := name.NewDigest(g.HelperImage); err != nil {
		return fmt.Errorf("helper image must be pinned by digest")
	}
	g.managedRuntime = render.ManagedRuntime(plan.Pod)
	plan.Pod.Spec.Containers[0].Image = g.image
	deps, err := g.dependencies(plan.Pod.Spec)
	if err != nil {
		return err
	}
	site := digest(g.site)
	g.areas = management.Revision(plan.Areas)
	g.legacyVersion = g.legacyDigest(plan, site)
	normalize(plan)

	// Spec changes to the single, stable Service/Route names cannot be
	// staged in parallel. Switch them only while this ordinal is drained.
	// Metadata and native areas within enabled egress can change online.
	var ingress []any
	for _, svc := range plan.Services {
		ingress = append(ingress, svc.Spec)
	}
	for _, route := range plan.Routes {
		ingress = append(ingress, route.GetName(), route.Object["spec"])
	}
	g.podHash = digest([]any{rendererVersion, plan.Pod, g.HelperImage, deps, site,
		plan.Conductor, plan.Allocatable, g.defaults.Reserve, len(plan.Egress.VNIs) > 0,
		claimDigest(g.set.Spec.VolumeClaimTemplate), ingress})
	g.version = digest([]any{g.podHash, g.areas, plan.Services, plan.Routes, plan.API, plan.Proxy,
		expansion(g.set.Spec.API), expansion(g.set.Spec.Proxy)})
	return nil
}

// Fixed names that happen to match ordinal zero and names derived from
// the ordinal have different expansion contracts. A later scale-out must
// not select a frozen single-worker template for the additional ordinals.
func expansion(e v1.Endpoint) [2]bool {
	var fixed [2]bool
	if e.HTTPRouteTemplate == nil {
		return fixed
	}
	spec := e.HTTPRouteTemplate.Spec
	_, fixed[0] = spec["hostnames"]
	rules, _ := spec["rules"].([]any)
	for _, v := range rules {
		rule, _ := v.(map[string]any)
		refs, _ := rule["backendRefs"].([]any)
		if len(refs) > 0 {
			fixed[1] = true
		}
	}
	return fixed
}

// Compare the stable defaults applied by the API or pilot-install. Do not
// hash runtime allocations, e.g. actual Service addresses or bound PVs.
func normalize(p *render.Plan) {
	spec := &p.Pod.Spec
	spec.EnableServiceLinks = ptr(false)
	if spec.SchedulerName == "" {
		spec.SchedulerName = v.DefaultSchedulerName
	}
	if spec.DNSPolicy == "" {
		spec.DNSPolicy = v.DNSClusterFirst
	}
	for _, group := range [][]v.Container{spec.InitContainers, spec.Containers} {
		for j := range group {
			if group[j].ImagePullPolicy == "" {
				group[j].ImagePullPolicy = v.PullIfNotPresent
			}
		}
	}
	for _, svc := range p.Services {
		if svc.Spec.SessionAffinity == "" {
			svc.Spec.SessionAffinity = v.ServiceAffinityNone
		}
		if svc.Spec.InternalTrafficPolicy == nil {
			svc.Spec.InternalTrafficPolicy = ptr(v.ServiceInternalTrafficPolicyCluster)
		}
	}
	for _, r := range p.Routes {
		if len(r.GetLabels()) == 0 {
			r.SetLabels(nil)
		}
		if len(r.GetAnnotations()) == 0 {
			r.SetAnnotations(nil)
		}
	}
}

func claimDigest(template *v.PersistentVolumeClaim) string {
	if template == nil {
		return ""
	}
	claim := template.DeepCopy()
	if len(claim.Labels) == 0 {
		claim.Labels = nil
	}
	if len(claim.Annotations) == 0 {
		claim.Annotations = nil
	}
	if claim.Spec.VolumeMode == nil {
		claim.Spec.VolumeMode = ptr(v.PersistentVolumeFilesystem)
	}
	return digest([]any{claim.Labels, claim.Annotations, claim.Spec})
}

// Exactly the previous format. It is only a migration guard; it is never
// used as a new target, nor as a fallback for an unknown historical input.
func (g *group) legacyDigest(plan *render.Plan, site string) string {
	t := g.set.Spec.Template.DeepCopy()
	t.Spec.Affinity, t.Spec.Tolerations, t.Spec.NodeSelector, t.Spec.TopologySpreadConstraints = nil, nil, nil, nil
	return digest(map[string]any{"image": g.image, "helper": g.legacyHelper, "template": t,
		"resources": plan.Pod.Spec.Containers[0].Resources, "reserve": g.defaults.Reserve,
		"siteRevision": site, "conductorRevision": digest(plan.Conductor), "localEgress": len(plan.Egress.VNIs) > 0})
}

// A receipt authenticates the object actually stored, not just a name that
// may have been reused. The effective digest is rechecked after re-rendering.
func (g *group) snapshot(name, expected string) (map[string][]byte, error) {
	x, err := g.get(secrets, name)
	if err != nil {
		return nil, err
	}
	if x == nil || x.GetDeletionTimestamp() != nil || checkOwner(x, g.parent) != nil || x.Object["immutable"] != true {
		return nil, fmt.Errorf("missing or invalid immutable snapshot %s", name)
	}
	s, err := decode[v.Secret](x)
	if err != nil || digest(s.Data) != expected {
		return nil, fmt.Errorf("snapshot %s failed integrity check", name)
	}
	return s.Data, nil
}

func (g *group) revisionData(version string) (map[string]any, error) {
	r, err := g.get(revisions, g.revisionName(version))
	if err != nil {
		return nil, err
	}
	if r == nil || r.GetDeletionTimestamp() != nil || checkOwner(r, g.parent) != nil {
		return nil, fmt.Errorf("missing or invalid ControllerRevision %s", version)
	}
	data, ok := r.Object["data"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("malformed ControllerRevision %s", version)
	}
	return data, nil
}

func (g *group) readInputs(version string) (*revisionInputs, map[string]any, error) {
	data, err := g.revisionData(version)
	if err != nil {
		return nil, nil, err
	}
	n := g.revisionName(version)
	if data["renderer"] != rendererVersion || data["inputSecret"] != n+"-inputs" || data["siteSecret"] != n+"-site" {
		return nil, nil, fmt.Errorf("revision %s lacks supported frozen inputs", version)
	}
	hash, _ := data["inputRevision"].(string)
	files, err := g.snapshot(n+"-inputs", hash)
	if err != nil {
		return nil, nil, err
	}
	in := &revisionInputs{}
	if err = json.Unmarshal(files["inputs.json"], in); err != nil || in.Image != data["image"] || in.Helper != data["helper"] {
		return nil, nil, fmt.Errorf("invalid frozen inputs for revision %s", version)
	}
	return in, data, nil
}

// This path is independent of both the latest candidate and mutable site
// files. It remains usable if a later change cannot even be rendered.
func (g *group) forRevision(version string) (*group, error) {
	if version == "" {
		return nil, fmt.Errorf("missing Worker revision")
	}
	if g.configErr == nil && version == g.legacyVersion {
		data, err := g.revisionData(version)
		if err != nil {
			return nil, err
		}
		if data["image"] != g.image || data["helper"] != g.legacyHelper || data["siteRevision"] != digest(g.site) {
			return nil, fmt.Errorf("legacy revision %s does not match the live configuration", version)
		}
		return g, nil
	}
	in, data, err := g.readInputs(version)
	if err != nil {
		return nil, err
	}
	hash, _ := data["siteRevision"].(string)
	site, err := g.snapshot(g.revisionName(version)+"-site", hash)
	if err != nil {
		return nil, err
	}
	f, set := *g, *g.set
	set.Spec = in.Spec
	// A later scale request must not invalidate historically valid
	// single-replica hostnames. Lifecycle decisions use the operation's
	// recorded TargetReplicas independently of these render inputs.
	set.Spec.UpdateStrategy = g.set.Spec.UpdateStrategy
	f.set, f.site, f.image, f.configErr = &set, site, in.Image, nil
	f.applyDefaults(in)
	f.defaults.Conductor = site["conductor.yaml"]
	if err = f.verifyImage(f.image); err != nil {
		return nil, err
	}
	if err = f.fingerprint(); err != nil {
		return nil, err
	}
	if f.version != version || f.podHash != data["podHash"] {
		return nil, fmt.Errorf("effective behavior changed for frozen revision %s", version)
	}
	return &f, nil
}

// Called only after the entire candidate has passed preflight. A retry may
// encounter a previously created equivalent revision with different raw
// inputs, e.g. an explicit default. Verify that stored revision in full.
func (g *group) commitPin() error {
	if g.configErr != nil || g.version == "" {
		return fmt.Errorf("cannot commit an invalid revision")
	}
	n := g.revisionName(g.version)
	r, err := g.get(revisions, n)
	if err != nil {
		return err
	}
	if r == nil {
		in := revisionInputs{Spec: g.set.Spec, Defaults: g.defaults, Helper: g.HelperImage, Image: g.image, SiteConfig: g.siteConfig, SiteSecret: g.siteSecret, LegacyHelper: g.legacyHelper}
		in.Defaults.Conductor = nil
		in.Spec.Replicas, in.Spec.UpdateStrategy = nil, v1.UpdateStrategy{}
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		if _, err = g.owned(secrets, secret(n+"-site", g.site), g.parent); err != nil {
			return fmt.Errorf("persist immutable site snapshot: %w", err)
		}
		input, err := g.owned(secrets, secret(n+"-inputs", map[string][]byte{"inputs.json": raw}), g.parent)
		if err != nil {
			return fmt.Errorf("persist immutable template snapshot: %w", err)
		}
		stored, err := decode[v.Secret](input)
		if err != nil {
			return err
		}
		data := map[string]any{"renderer": rendererVersion, "image": g.image, "helper": g.HelperImage, "podHash": g.podHash,
			"siteSecret": n + "-site", "siteRevision": digest(g.site), "inputSecret": n + "-inputs", "inputRevision": digest(stored.Data)}
		r = encode(map[string]any{"apiVersion": "apps/v1", "kind": "ControllerRevision",
			"metadata": map[string]any{"name": n}, "revision": g.set.Generation, "data": data})
		if _, err = g.owned(revisions, r, g.parent); err != nil {
			return err
		}
	}
	stored, err := g.forRevision(g.version)
	if err != nil {
		return err
	}
	// Even when a new spelling of the spec fingerprints identically,
	// use the original representation for reconciliation. This avoids
	// changing a live Service's desired hash for an explicit default.
	stored.set.Spec.Replicas = g.set.Spec.Replicas
	g.set, g.defaults, g.site = stored.set, stored.defaults, stored.site
	g.legacyVersion = stored.legacyVersion
	a := g.parent.GetAnnotations()
	base := a[prefix+"defaults-revision"]
	if base == "" {
		base = g.version
	}
	pins := map[string]string{prefix + "image-pin": g.image, prefix + "image-source": g.imageSource,
		prefix + "using-default": strconv.FormatBool(g.usingDefault), prefix + "defaults-revision": base}
	for key, value := range pins {
		if a[key] != value {
			updated, err := g.patch(sets, g.parent, map[string]any{"annotations": pins})
			if err != nil {
				return err
			}
			g.parent = updated
			break
		}
	}
	return nil
}
