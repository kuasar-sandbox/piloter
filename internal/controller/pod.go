// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/kuasar-sandbox/piloter/internal/management"
	"github.com/kuasar-sandbox/piloter/internal/render"
	v "k8s.io/api/core/v1"
	rb "k8s.io/api/rbac/v1"
	m "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"
)

var siteFiles = map[string]string{
	"manifest.yaml":  "/etc/node-infra/manifest.yaml",
	"conductor.yaml": "/etc/node-conductor/conf.d/50-platform.yaml",
	"proxy.yaml":     "/etc/node-proxy/conf.d/50-platform.yaml",
	"vswitch.yaml":   "/etc/connector-vswitch/conf.d/50-platform.yaml",
	"telemetry.yaml": "/etc/node-telemetry/conf.d/50-platform.yaml",
}

func (i *instance) index() string { return strconv.Itoa(int(i.w.Spec.Ordinal)) }
func (i *instance) slot() string {
	slot := string(i.set.UID) + "-" + i.index()
	if generation := i.w.Status.ActiveDataGeneration; generation != "" && generation != legacyGeneration {
		slot += "-" + generation
	}
	return slot
}
func (i *instance) id() string { return "pilot-" + string(i.w.UID) }
func (i *instance) labels() map[string]string {
	return map[string]string{setID: string(i.set.UID), prefix + "ordinal": i.index()}
}

func (i *instance) access() error {
	name := i.id()
	a := newObject("ServiceAccount", name, accounts)
	a.Object["automountServiceAccountToken"] = false
	if _, err := i.owned(accounts, a, i.x); err != nil {
		return err
	}
	r := rb.Role{TypeMeta: m.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "Role"}, ObjectMeta: m.ObjectMeta{Name: name}, Rules: []rb.PolicyRule{{APIGroups: []string{""}, Resources: []string{"pods"}, ResourceNames: []string{i.w.Name}, Verbs: []string{"get"}}}}
	if _, err := i.owned(roles, encode(r), i.x); err != nil {
		return err
	}
	b := rb.RoleBinding{TypeMeta: m.TypeMeta{APIVersion: r.APIVersion, Kind: "RoleBinding"}, ObjectMeta: m.ObjectMeta{Name: name}, Subjects: []rb.Subject{{Kind: "ServiceAccount", Name: name, Namespace: i.Namespace}}, RoleRef: rb.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: name}}
	_, err := i.owned(bindings, encode(b), i.x)
	return err
}
func secret(name string, data map[string][]byte) *obj {
	imm := true
	return encode(v.Secret{TypeMeta: m.TypeMeta{APIVersion: "v1", Kind: "Secret"}, ObjectMeta: m.ObjectMeta{Name: name}, Immutable: &imm, Data: data})
}

// The marker is retained separately: losing the data claim AND its Secret
// must not turn a previously provisioned ordinal into a new installation.
func (i *instance) storage() (*obj, []byte, error) {
	slot := i.slot()
	s := &i.w.Status
	if s.DataClaimName != "" && s.DataClaimName != "data-"+slot {
		return nil, nil, fmt.Errorf("data claim does not match active generation")
	}
	if err := i.verifyHistory(); err != nil {
		return nil, nil, err
	}
	claim, err := i.get(pvc, "data-"+slot)
	if err != nil {
		return nil, nil, err
	}
	key, err := i.get(secrets, "key-"+slot)
	if err != nil {
		return nil, nil, err
	}
	mark, err := i.get(cms, "bound-"+slot)
	if err != nil {
		return nil, nil, err
	}
	for _, x := range []*obj{claim, key, mark} {
		if x != nil && (x.GetDeletionTimestamp() != nil || x.GetLabels()[setID] != string(i.set.UID) || x.GetLabels()[prefix+"ordinal"] != i.index()) {
			return nil, nil, fmt.Errorf("retained storage ownership conflict at %s", x.GetName())
		}
	}
	if claim == nil {
		if key != nil || mark != nil || s.DataClaimUID != "" || s.DataVolumeUID != "" || s.AuthorizedPodUID != "" {
			return nil, nil, fmt.Errorf("original claim missing for %s", i.w.Name)
		}
		t, err := i.claimObject(slot)
		if err != nil {
			return nil, nil, err
		}
		claim, err = i.create(pvc, t)
		if err != nil {
			return nil, nil, err
		}
		if name, _, _ := unstructured.NestedString(claim.Object, "spec", "volumeName"); name != "" {
			return nil, nil, fmt.Errorf("newly admitted claim was pre-bound")
		}
	}
	if err := validateDataSource(claim); err != nil {
		return nil, nil, err
	}
	if s.DataClaimUID != "" && s.DataClaimUID != claim.GetUID() {
		return nil, nil, fmt.Errorf("claim UID changed")
	}
	if key == nil {
		if mark != nil || s.DataKeyUID != "" || s.DataVolumeUID != "" || s.AuthorizedPodUID != "" {
			return nil, nil, fmt.Errorf("original database key missing")
		}
		k := secret("key-"+slot, map[string][]byte{"key": []byte(management.Random())})
		k.SetLabels(i.labels())
		key, err = i.create(secrets, k)
		if err != nil {
			return nil, nil, err
		}
	}
	if s.DataKeyUID != "" && s.DataKeyUID != key.GetUID() {
		return nil, nil, fmt.Errorf("database key UID changed")
	}
	s.DataKeyUID = key.GetUID()
	s.DataClaimName = claim.GetName()
	s.DataClaimUID = claim.GetUID()
	k, err := decode[v.Secret](key)
	if err != nil || k.Immutable == nil || !*k.Immutable || len(k.Data["key"]) != 64 {
		return nil, nil, fmt.Errorf("invalid persisted encryption key")
	}
	if mark != nil {
		if mark.Object["immutable"] != true || mark.GetUID() == "" || s.DataBindingUID != "" && s.DataBindingUID != mark.GetUID() {
			return nil, nil, fmt.Errorf("original binding record UID changed")
		}
		data, _, _ := unstructured.NestedStringMap(mark.Object, "data")
		if !i.matchesGeneration(data) || data["claim"] != string(s.DataClaimUID) || data["key"] != string(s.DataKeyUID) ||
			data["volume"] == "" || s.DataVolumeUID != "" && data["volume"] != string(s.DataVolumeUID) {
			return nil, nil, fmt.Errorf("retained claim or Secret identity mismatch")
		}
		s.DataVolumeUID = types.UID(data["volume"])
		s.DataBindingUID = mark.GetUID()
	} else if s.DataBindingUID != "" || s.DataVolumeUID != "" || s.AuthorizedPodUID != "" {
		return nil, nil, fmt.Errorf("original volume binding record missing")
	}
	return claim, k.Data["key"], nil
}
func (i *instance) boundVolume(c *v.PersistentVolumeClaim) (*v.PersistentVolume, error) {
	if c.UID == "" || c.UID != i.w.Status.DataClaimUID {
		return nil, fmt.Errorf("claim UID changed")
	}
	if c.Status.Phase != v.ClaimBound || c.Spec.VolumeName == "" {
		return nil, fmt.Errorf("waiting for bound PVC")
	}
	x, err := i.get(pv, c.Spec.VolumeName)
	if err != nil {
		return nil, err
	}
	if x == nil || x.GetDeletionTimestamp() != nil {
		return nil, fmt.Errorf("PV unavailable")
	}
	vol, err := decode[v.PersistentVolume](x)
	if err != nil {
		return nil, err
	}
	if vol.Spec.ClaimRef == nil || vol.Spec.ClaimRef.UID != c.UID || vol.Status.Phase != v.VolumeBound {
		return nil, fmt.Errorf("PV binding mismatch")
	}
	s := &i.w.Status
	if s.DataVolumeUID != "" && s.DataVolumeUID != vol.UID {
		return nil, fmt.Errorf("bound PV UID changed")
	}
	if vol.UID == "" {
		return nil, fmt.Errorf("bound volume has no UID")
	}
	return vol, nil
}

func (i *instance) recordVolume(claim *obj, node *obj) error {
	c, err := decode[v.PersistentVolumeClaim](claim)
	if err != nil {
		return err
	}
	vol, err := i.boundVolume(c)
	if err != nil {
		return err
	}
	s := &i.w.Status
	if err := i.validatePodData(); err != nil {
		return err
	}
	data := map[string]string{"claim": string(c.UID), "key": string(s.DataKeyUID), "volume": string(vol.UID)}
	if s.ActiveDataGeneration != "" && s.ActiveDataGeneration != legacyGeneration {
		data["generation"], data["imageDigest"] = s.ActiveDataGeneration, s.DataImageDigest
	}
	switch {
	case vol.Spec.CSI != nil:
		data["driver"] = vol.Spec.CSI.Driver
		data["handle"] = vol.Spec.CSI.VolumeHandle
	case vol.Spec.Local != nil:
		data["node"] = string(node.GetUID())
		data["path"] = vol.Spec.Local.Path
	case vol.Spec.HostPath != nil:
		data["node"] = string(node.GetUID())
		data["path"] = vol.Spec.HostPath.Path
	default:
		data["source"] = digest(vol.Spec.PersistentVolumeSource)
	}
	if err := i.validatePhysicalVolume(data); err != nil {
		return err
	}
	mark, err := i.get(cms, "bound-"+i.slot())
	if err != nil {
		return err
	}
	if mark == nil {
		if s.DataBindingUID != "" || s.DataVolumeUID != "" || s.AuthorizedPodUID != "" {
			return fmt.Errorf("original volume binding record missing")
		}
		t := newObject("ConfigMap", "bound-"+i.slot(), cms)
		t.SetLabels(i.labels())
		t.Object["immutable"] = true
		unstructured.SetNestedStringMap(t.Object, data, "data")
		mark, err = i.create(cms, t)
		if err != nil {
			return err
		}
	}
	old, _, _ := unstructured.NestedStringMap(mark.Object, "data")
	if mark.GetDeletionTimestamp() != nil || mark.Object["immutable"] != true || mark.GetUID() == "" ||
		s.DataBindingUID != "" && s.DataBindingUID != mark.GetUID() || !maps.Equal(old, data) {
		return fmt.Errorf("stored volume identity mismatch")
	}
	s.DataBindingUID = mark.GetUID()
	s.DataVolumeUID = vol.UID
	return nil
}

// Retries before creation (including an ambiguous API timeout) use one
// Secret. A different Worker UID, revision or preceding Pod UID starts a
// distinct attempt. The retained database key is not owned by the Worker.
func (i *instance) runtimeSecretName() string {
	var previous types.UID
	if ref := i.w.Status.PodRef; ref != nil {
		previous = ref.UID
	}
	return i.id() + "-" + management.Revision([]byte(i.version+"/"+string(previous)))
}

// Call only after the previous Pod has gone and its exit has been accounted
// for. Keep the current attempt if a timed-out create is about to be retried.
func (i *instance) cleanupRuntimeSecrets(keep string) error {
	items, err := i.list(secrets, workerID+"="+string(i.w.UID))
	if err != nil {
		return err
	}
	for j := range items {
		s := &items[j]
		if s.GetName() == keep || !strings.HasPrefix(s.GetName(), i.id()+"-") || !m.IsControlledBy(s, i.x) {
			continue
		}
		p, err := i.get(pods, i.w.Name)
		if err != nil {
			return err
		}
		if p != nil {
			return fmt.Errorf("Pod appeared during credential cleanup")
		}
		if err := i.remove(secrets, s); err != nil {
			return err
		}
	}
	return nil
}

func (i *instance) runtimeSecretData(plan *render.Plan, key []byte) (map[string][]byte, error) {
	data := maps.Clone(i.site)
	var conf map[string]any
	if err := yaml.Unmarshal(plan.Conductor, &conf); err != nil {
		return nil, err
	}
	conf["encryption_key"] = string(key)
	b, err := yaml.Marshal(conf)
	if err != nil {
		return nil, err
	}
	data["instance.yaml"] = b
	return data, nil
}

func (i *instance) runtimeSecretObject(plan *render.Plan, key []byte) (*obj, error) {
	data, err := i.runtimeSecretData(plan, key)
	if err != nil {
		return nil, err
	}
	creds, err := management.Credentials()
	if err != nil {
		return nil, err
	}
	maps.Copy(data, creds)
	return secret(i.runtimeSecretName(), data), nil
}

func (i *instance) runtimeSecret(plan *render.Plan, key []byte) (string, error) {
	desired, err := i.runtimeSecretObject(plan, key)
	if err != nil {
		return "", err
	}
	stored, err := i.owned(secrets, desired, i.x)
	if err != nil {
		return "", err
	}
	// Credentials are unique to each Pod attempt. Never start from a
	// previous attempt using a different database key or site files.
	actual, err := decode[v.Secret](stored)
	if err != nil {
		return "", err
	}
	want, err := decode[v.Secret](desired)
	if err != nil {
		return "", err
	}
	for k, value := range want.Data {
		if k != "token" && k != "tls.crt" && k != "tls.key" && !bytes.Equal(value, actual.Data[k]) {
			return "", fmt.Errorf("runtime Secret %s has stale site data", desired.GetName())
		}
	}
	return desired.GetName(), nil
}
func (i *instance) pod(plan *render.Plan, key []byte) (*obj, error) {
	if err := i.access(); err != nil {
		return nil, err
	}
	name, err := i.runtimeSecret(plan, key)
	if err != nil {
		return nil, err
	}
	out, err := i.podObject(plan, name)
	if err != nil {
		return nil, err
	}
	return i.create(pods, out)
}

// podObject is shared by creation and preflight. It must have no side effects.
func (i *instance) podObject(plan *render.Plan, name string) (*obj, error) {
	p := plan.Pod.DeepCopy()
	spec := &p.Spec
	main := &spec.Containers[0]
	if p.Labels == nil {
		p.Labels = map[string]string{}
	}
	p.Labels[revLabel] = i.version
	p.Labels[prefix+"pod-hash"] = i.podHash
	p.Finalizers = []string{final}
	if p.Annotations == nil {
		p.Annotations = map[string]string{}
	}
	p.Annotations[prefix+"runtime-secret"] = name
	p.Annotations[management.Generation] = i.w.Status.ActiveDataGeneration
	p.Annotations[management.Writers] = i.writers()
	if generation := i.initializing(); generation != "" {
		p.Annotations[management.Initializing] = generation
	}
	if len(plan.Egress.VNIs) != 0 {
		p.Annotations[prefix+"initial-areas"] = management.Revision(plan.Areas)
	}
	main.Image = i.image
	spec.ServiceAccountName = i.id()
	spec.EnableServiceLinks = ptr(false)
	spec.InitContainers = append(spec.InitContainers, v.Container{Name: "pilot-install", Image: i.HelperImage, Args: []string{"install", "/out/pilot-ctl"}, VolumeMounts: []v.VolumeMount{{Name: "pilot-bin", MountPath: "/out"}}, SecurityContext: &v.SecurityContext{AllowPrivilegeEscalation: ptr(false), ReadOnlyRootFilesystem: ptr(true), Capabilities: &v.Capabilities{Drop: []v.Capability{"ALL"}}}})
	mount := func(n, path, sub string, ro bool) {
		main.VolumeMounts = append(main.VolumeMounts, v.VolumeMount{Name: "pilot-" + n, MountPath: path, SubPath: sub, ReadOnly: ro})
	}
	add := func(n string, src v.VolumeSource) {
		spec.Volumes = append(spec.Volumes, v.Volume{Name: "pilot-" + n, VolumeSource: src})
	}
	for _, d := range []string{"run", "tmp", "run/lock"} {
		n := strings.ReplaceAll(d, "/", "-")
		add(n, v.VolumeSource{EmptyDir: &v.EmptyDirVolumeSource{Medium: v.StorageMediumMemory}})
		mount(n, "/"+d, "", false)
	}
	add("bin", v.VolumeSource{EmptyDir: &v.EmptyDirVolumeSource{}})
	mount("bin", "/opt/pilot/pilot-ctl", "pilot-ctl", true)
	add("data", v.VolumeSource{PersistentVolumeClaim: &v.PersistentVolumeClaimVolumeSource{ClaimName: i.w.Status.DataClaimName}})
	mount("data", "/var/lib/node-infra", "", false)
	add("site", v.VolumeSource{Secret: &v.SecretVolumeSource{SecretName: name, DefaultMode: ptr(int32(0400))}})
	for _, k := range slices.Sorted(maps.Keys(i.site)) {
		mount("site", siteFiles[k], k, true)
	}
	mount("site", "/etc/node-conductor/conf.d/90-instance.yaml", "instance.yaml", true)
	for _, file := range []string{"tls.crt", "tls.key", "token"} {
		mount("site", "/opt/pilot/auth/"+file, file, true)
	}
	add("network", v.VolumeSource{ConfigMap: &v.ConfigMapVolumeSource{LocalObjectReference: v.LocalObjectReference{Name: i.id() + "-areas"}}})
	mount("network", "/opt/pilot/net", "", true)
	field := func(field string) *v.ObjectFieldSelector {
		return &v.ObjectFieldSelector{APIVersion: "v1", FieldPath: field}
	}
	add("identity", v.VolumeSource{DownwardAPI: &v.DownwardAPIVolumeSource{Items: []v.DownwardAPIVolumeFile{{Path: "pod", FieldRef: field("metadata.uid")}, {Path: "worker", FieldRef: field("metadata.labels['" + workerID + "']")}}}})
	mount("identity", "/opt/pilot/identity", "", true)
	add("access", v.VolumeSource{Projected: &v.ProjectedVolumeSource{DefaultMode: ptr(int32(0400)), Sources: []v.VolumeProjection{
		{ServiceAccountToken: &v.ServiceAccountTokenProjection{ExpirationSeconds: ptr(int64(1200)), Path: "token"}},
		{ConfigMap: &v.ConfigMapProjection{LocalObjectReference: v.LocalObjectReference{Name: "kube-root-ca.crt"}, Items: []v.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}}}},
		{DownwardAPI: &v.DownwardAPIProjection{Items: []v.DownwardAPIVolumeFile{{Path: "namespace", FieldRef: field("metadata.namespace")}}}},
	}}})
	mount("access", "/var/run/secrets/kubernetes.io/serviceaccount", "", true)
	main.Env = append(main.Env, v.EnvVar{Name: "NODE_INFRA_CRI", Value: "1"}, v.EnvVar{Name: "PILOT_SET_UID", Value: string(i.set.UID)}, v.EnvVar{Name: "PILOT_ORDINAL", Value: i.index()}, v.EnvVar{Name: "PILOT_WORKER_UID", Value: string(i.w.UID)})
	for _, x := range [][2]string{{"PILOT_POD_NAME", "metadata.name"}, {"PILOT_NAMESPACE", "metadata.namespace"}, {"PILOT_POD_UID", "metadata.uid"}, {"POD_IP", "status.podIP"}} {
		main.Env = append(main.Env, v.EnvVar{Name: x[0], ValueFrom: &v.EnvVarSource{FieldRef: field(x[1])}})
	}
	out := encode(p)
	bind(out, i.x)
	return out, nil
}
func ptr[T any](x T) *T { return &x }
