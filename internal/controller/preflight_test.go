// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"encoding/json"
	"strings"
	"testing"

	av "k8s.io/api/admission/v1"
	m "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic/fake"
)

func TestStrictEmbeddedTemplates(t *testing.T) {
	for key, input := range map[string]string{
		"limit":         `{"resources":{"limit":{"cpu":"4"}}}`,
		"nodeSelectorr": `{"template":{"spec":{"nodeSelectorr":{"kvm":"enabled"}}}}`,
		"Image":         `{"template":{"spec":{"containers":[{"name":"worker","Image":"unexpected"}]}}}`,
		"resource":      `{"volumeClaimTemplate":{"spec":{"resource":{"requests":{"storage":"10Gi"}}}}}`,
		"targetProt":    `{"api":{"serviceTemplate":{"spec":{"ports":[{"targetProt":3000}]}}}}`,
	} {
		t.Run(key, func(t *testing.T) {
			raw := &obj{}
			if err := json.Unmarshal([]byte(input), &raw.Object); err != nil {
				t.Fatal(err)
			}
			raw.Object = map[string]any{"spec": raw.Object}
			if _, err := decodeSet(raw); err == nil || !strings.Contains(err.Error(), key) {
				t.Fatalf("expected error identifying %q, got %v", key, err)
			}
			g := group{parent: raw}
			if err := g.validateInput(); err == nil || !strings.Contains(err.Error(), key) {
				t.Fatalf("stored object not revalidated: %v", err)
			}
		})
	}
}

func TestRetainedBindingLifetime(t *testing.T) {
	const uid = "01234567-0123-4123-8123-0123456789ab"
	parent := newObject("WorkerSet", "lab", sets)
	parent.SetNamespace("lab")
	parent.SetUID(uid)
	client := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[resource]string{sets: "WorkerSetList"}, parent)
	c := scope{&Controller{Client: client, Namespace: "lab", OperatorUser: "operator"}, t.Context()}
	marker := newObject("ConfigMap", "bound-"+uid+"-0", cms)
	marker.SetNamespace("lab")
	marker.SetLabels(map[string]string{setID: uid})
	b, err := marker.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	r := &av.AdmissionRequest{Namespace: "lab", Resource: m.GroupVersionResource{Resource: "configmaps"}}
	r.Operation, r.Object.Raw = av.Create, b
	if c.admit(r) == nil {
		t.Fatal("accepted forged marker")
	}
	r.UserInfo.Username = "operator"
	if err := c.admit(r); err != nil {
		t.Fatal(err)
	}
	r.UserInfo.Username = "user"
	r.Operation, r.OldObject.Raw, r.Object.Raw = av.Delete, b, nil
	if c.admit(r) == nil {
		t.Fatal("removed marker for live WorkerSet")
	}
	if err := c.remove(sets, parent); err != nil {
		t.Fatal(err)
	}
	if err := c.admit(r); err != nil {
		t.Fatalf("cleanup after deletion: %v", err)
	}
}
