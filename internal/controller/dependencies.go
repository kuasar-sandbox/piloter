// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"

	"github.com/google/go-containerregistry/pkg/name"
	v "k8s.io/api/core/v1"
)

// Only the custom Pod template is examined here. Pilot injects its own
// runtime credentials, service-account projection and reloadable network
// file later; each has a separate identity/receipt protocol.
func (g *group) dependencies(s v.PodSpec) (map[string]string, error) {
	type ref struct {
		resource resource
		name     string
	}
	refs := map[ref][]string{}
	add := func(r resource, n, key string) {
		id := ref{r, n}
		refs[id] = append(refs[id], key)
	}
	volume := func(r resource, n string, items []v.KeyToPath) {
		add(r, n, "")
		for _, item := range items {
			add(r, n, item.Key)
		}
	}
	for _, containers := range [][]v.Container{s.InitContainers, s.Containers} {
		for _, c := range containers {
			if _, err := name.NewDigest(c.Image); err != nil {
				return nil, fmt.Errorf("container %q image must be pinned by digest", c.Name)
			}
			for _, env := range c.EnvFrom {
				if m := env.ConfigMapRef; m != nil {
					add(cms, m.Name, "")
				}
				if x := env.SecretRef; x != nil {
					add(secrets, x.Name, "")
				}
			}
			for _, env := range c.Env {
				if env.ValueFrom == nil {
					continue
				}
				if m := env.ValueFrom.ConfigMapKeyRef; m != nil {
					add(cms, m.Name, m.Key)
				}
				if x := env.ValueFrom.SecretKeyRef; x != nil {
					add(secrets, x.Name, x.Key)
				}
			}
		}
	}
	for _, v := range s.Volumes {
		switch {
		case v.ConfigMap != nil:
			volume(cms, v.ConfigMap.Name, v.ConfigMap.Items)
		case v.Secret != nil:
			volume(secrets, v.Secret.SecretName, v.Secret.Items)
		case v.Projected != nil:
			for _, src := range v.Projected.Sources {
				switch {
				case src.ConfigMap != nil:
					volume(cms, src.ConfigMap.Name, src.ConfigMap.Items)
				case src.Secret != nil:
					volume(secrets, src.Secret.Name, src.Secret.Items)
				case src.DownwardAPI == nil:
					return nil, fmt.Errorf("volume %q has an unversioned projection", v.Name)
				}
			}
		case v.Image != nil:
			if _, err := name.NewDigest(v.Image.Reference); err != nil {
				return nil, fmt.Errorf("volume %q image must be pinned by digest", v.Name)
			}
		case v.EmptyDir != nil || v.DownwardAPI != nil:
		default:
			return nil, fmt.Errorf("volume %q cannot be frozen or isolated across data generations", v.Name)
		}
	}
	out := map[string]string{}
	for r, keys := range refs {
		x, err := g.get(r.resource, r.name)
		if err != nil {
			return nil, err
		}
		id := r.resource.Resource + "/" + r.name
		if x == nil || x.GetUID() == "" || x.GetDeletionTimestamp() != nil || x.Object["immutable"] != true {
			return nil, fmt.Errorf("template reference %s must exist and be immutable", id)
		}
		data, _ := x.Object["data"].(map[string]any)
		binary, _ := x.Object["binaryData"].(map[string]any)
		for _, k := range keys {
			if k != "" && data[k] == nil && binary[k] == nil {
				return nil, fmt.Errorf("template reference %s lacks key %q", id, k)
			}
		}
		out[id] = digest([]any{x.GetUID(), data, binary})
	}
	return out, nil
}
