// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"encoding/json"
	a "k8s.io/api/admission/v1"
	u "k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"testing"
)

func TestKubeletGracefulCompletion(t *testing.T) {
	sc := scope{&Controller{Namespace: "team", OperatorUser: "operator"}, t.Context()}
	for _, tc := range []struct {
		user                        string
		deleting, approved, allowed bool
	}{
		{"system:node:n1", true, true, true}, {"user", true, true, false}, {"system:node:n2", true, true, false},
		{"system:node:n1", false, true, false}, {"operator", false, false, false}, {"operator", false, true, true},
	} {
		req := &a.AdmissionRequest{Namespace: "team", Operation: a.Delete}
		req.Resource.Resource = "pods"
		req.UserInfo.Username = tc.user
		meta := map[string]any{"uid": "id", "labels": map[string]any{workerID: "abc"}}
		if tc.deleting {
			meta["deletionTimestamp"] = "2026-01-01T00:00:00Z"
		}
		if tc.approved {
			meta["annotations"] = map[string]any{approved: "id"}
		}
		req.OldObject.Raw, _ = json.Marshal(map[string]any{"metadata": meta, "spec": map[string]any{"nodeName": "n1"}})
		if err := sc.admit(req); (err == nil) != tc.allowed {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}
func TestResolvedExactParent(t *testing.T) {
	x := &u.Unstructured{}
	x.SetGeneration(2)
	p := map[string]any{"name": "gateway", "sectionName": "https"}
	u.SetNestedSlice(x.Object, []any{p}, "spec", "parentRefs")
	for _, tc := range []struct {
		section    string
		generation int64
		ok         bool
	}{{"https", 2, true}, {"http", 2, false}, {"https", 1, false}, {"", 2, false}} {
		parent := map[string]any{"name": "gateway"}
		if tc.section != "" {
			parent["sectionName"] = tc.section
		}
		var conditions []any
		for _, typ := range []string{"Accepted", "ResolvedRefs"} {
			conditions = append(conditions, map[string]any{"type": typ, "status": "True", "observedGeneration": tc.generation})
		}
		u.SetNestedSlice(x.Object, []any{map[string]any{"parentRef": parent, "conditions": conditions}}, "status", "parents")
		if resolved(x) != tc.ok {
			t.Fatalf("incorrect parent %+v", tc)
		}
	}
}
