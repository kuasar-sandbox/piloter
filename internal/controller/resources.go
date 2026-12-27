// SPDX-License-Identifier: Apache-2.0

// Package controller reconciles a single trusted application namespace.
package controller

import (
	"context"
	"errors"
	"fmt"
	"k8s.io/apimachinery/pkg/util/json"
	"reflect"
	"slices"
	"sync/atomic"

	pilot "github.com/kuasar-sandbox/piloter/api/v1alpha1"
	"github.com/kuasar-sandbox/piloter/internal/management"
	"github.com/kuasar-sandbox/piloter/internal/render"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

type obj = unstructured.Unstructured

const (
	prefix      = pilot.Group + "/"
	setID       = prefix + "set-uid"
	workerID    = prefix + "worker-uid"
	final       = prefix + "retire"
	maintenance = prefix + "maintenance"
	revLabel    = prefix + "revision"
	approved    = prefix + "delete-uid"
)

var (
	sets      = gvr(pilot.Group, pilot.Version, "workersets")
	workers   = gvr(pilot.Group, pilot.Version, "workers")
	pods      = core("pods")
	services  = core("services")
	secrets   = core("secrets")
	cms       = core("configmaps")
	pvc       = core("persistentvolumeclaims")
	pv        = core("persistentvolumes")
	nodes     = core("nodes")
	accounts  = core("serviceaccounts")
	roles     = gvr("rbac.authorization.k8s.io", "v1", "roles")
	bindings  = gvr("rbac.authorization.k8s.io", "v1", "rolebindings")
	revisions = gvr("apps", "v1", "controllerrevisions")
	routes    = gvr("gateway.networking.k8s.io", "v1", "httproutes")
	slicesAPI = gvr("discovery.k8s.io", "v1", "endpointslices")
)

type resource = schema.GroupVersionResource

func gvr(group, version, res string) resource {
	return resource{Group: group, Version: version, Resource: res}
}
func core(res string) resource { return gvr("", "v1", res) }

type Controller struct {
	Client                               dynamic.Interface
	Namespace, HelperImage, OperatorUser string
	Defaults                             render.Defaults
	SiteConfig, SiteSecret               string
	CompatibleImages                     []string
	metrics                              telemetry
	Leader                               atomic.Bool
	Events                               bool
}
type scope struct {
	*Controller
	ctx context.Context
}

func (c scope) api(r resource) dynamic.ResourceInterface {
	if r == nodes || r == pv {
		return c.Client.Resource(r)
	}
	return c.Client.Resource(r).Namespace(c.Namespace)
}
func (c scope) get(r resource, name string) (*obj, error) {
	x, err := c.api(r).Get(c.ctx, name, meta.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	return x, err
}
func (c scope) list(r resource, selector string) ([]obj, error) {
	l, err := c.api(r).List(c.ctx, meta.ListOptions{LabelSelector: selector})
	if err != nil {
		return nil, err
	}
	return l.Items, nil
}
func (c scope) remove(r resource, v *obj) error {
	id := v.GetUID()
	err := c.api(r).Delete(c.ctx, v.GetName(), meta.DeleteOptions{Preconditions: &meta.Preconditions{UID: &id}})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}
func (c scope) patch(r resource, v *obj, metadata map[string]any) (*obj, error) {
	metadata["resourceVersion"] = v.GetResourceVersion()
	metadata["uid"] = v.GetUID()
	b, _ := json.Marshal(map[string]any{"metadata": metadata})
	return c.api(r).Patch(c.ctx, v.GetName(), types.MergePatchType, b, meta.PatchOptions{})
}
func (c scope) protect(r resource, v *obj, on bool) error {
	fs := v.GetFinalizers()
	if slices.Contains(fs, final) == on {
		return nil
	}
	if on {
		fs = append(fs, final)
	} else {
		fs = slices.DeleteFunc(slices.Clone(fs), func(s string) bool { return s == final })
	}
	_, err := c.patch(r, v, map[string]any{"finalizers": fs})
	return err
}
func decode[T any](v *obj) (*T, error) {
	if v == nil {
		return nil, nil
	}
	b, err := v.MarshalJSON()
	if err != nil {
		return nil, err
	}
	var t T
	err = json.Unmarshal(b, &t)
	return &t, err
}
func encode(v any) *obj {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	var o obj
	if err = json.Unmarshal(b, &o.Object); err != nil {
		panic(err)
	}
	return &o
}
func digest(v any) string { b, _ := json.Marshal(v); return management.Revision(b) }
func owner(v *obj) meta.OwnerReference {
	block := true
	return meta.OwnerReference{APIVersion: v.GetAPIVersion(), Kind: v.GetKind(), Name: v.GetName(), UID: v.GetUID(), Controller: &block, BlockOwnerDeletion: &block}
}
func bind(v *obj, parent *obj) {
	v.SetOwnerReferences([]meta.OwnerReference{owner(parent)})
	ls := v.GetLabels()
	if ls == nil {
		ls = map[string]string{}
	}
	if parent.GetKind() == "Worker" {
		ls[workerID] = string(parent.GetUID())
		ls[setID] = parent.GetLabels()[setID]
	} else {
		ls[setID] = string(parent.GetUID())
	}
	v.SetLabels(ls)
}
func checkOwner(v, parent *obj) error {
	if !meta.IsControlledBy(v, parent) {
		return fmt.Errorf("%s %s belongs to another owner", v.GetKind(), v.GetName())
	}
	return nil
}
func (c scope) create(r resource, v *obj) (*obj, error) {
	v.SetNamespace(c.Namespace)
	return c.api(r).Create(c.ctx, v, meta.CreateOptions{FieldValidation: "Strict"})
}
func newObject(kind, name string, r resource) *obj {
	v := &obj{}
	v.SetAPIVersion(r.GroupVersion().String())
	v.SetKind(kind)
	v.SetName(name)
	return v
}
func (c scope) status(r resource, v *obj, s any) error {
	target := encode(map[string]any{"status": s}).Object["status"]
	if reflect.DeepEqual(target, v.Object["status"]) {
		return nil
	}
	cp := v.DeepCopy()
	cp.Object["status"] = target
	_, err := c.api(r).UpdateStatus(c.ctx, cp, meta.UpdateOptions{})
	if err == nil {
		c.recordTransition(v, cp)
	}
	return err
}
func (c scope) owned(r resource, v, parent *obj) (*obj, error) {
	bind(v, parent)
	old, err := c.get(r, v.GetName())
	if err != nil {
		return nil, err
	}
	if old == nil {
		return c.create(r, v)
	}
	if err = checkOwner(old, parent); err != nil {
		return nil, err
	}
	if old.GetDeletionTimestamp() != nil {
		return nil, errors.New("waiting for dependent deletion")
	}
	return old, nil
}
