// SPDX-License-Identifier: Apache-2.0

// Package v1alpha1 contains the wire format of the Pilot control-plane API.
package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	Group      = "pilot.kuasar-sandbox.io"
	Version    = "v1alpha1"
	APIVersion = Group + "/" + Version
)

type WorkerSet struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              WorkerSetSpec   `json:"spec"`
	Status            WorkerSetStatus `json:"status,omitempty"`
}

type UpdateStrategy struct {
	DrainPolicy string `json:"drainPolicy,omitempty"`
}

type WorkerSetSpec struct {
	UpdateStrategy      UpdateStrategy                `json:"updateStrategy,omitempty"`
	Replicas            *int32                        `json:"replicas,omitempty"`
	Image               string                        `json:"image,omitempty"`
	HelperImage         string                        `json:"helperImage,omitempty"`
	Resources           corev1.ResourceRequirements   `json:"resources,omitempty"`
	Template            corev1.PodTemplateSpec        `json:"template,omitempty"`
	VolumeClaimTemplate *corev1.PersistentVolumeClaim `json:"volumeClaimTemplate,omitempty"`
	ConfigMapRef        *corev1.LocalObjectReference  `json:"configMapRef,omitempty"`
	SecretRef           *corev1.LocalObjectReference  `json:"secretRef,omitempty"`
	API                 Endpoint                      `json:"api,omitempty"`
	Proxy               Endpoint                      `json:"proxy,omitempty"`
	Egress              Egress                        `json:"egress,omitempty"`
}

func (s WorkerSetSpec) Count() int32 {
	if s.Replicas == nil {
		return 1
	}
	return *s.Replicas
}

type Endpoint struct {
	DomainSuffix string `json:"domainSuffix,omitempty"`
	// A nil prefix selects the endpoint default. An explicit empty prefix omits it.
	DomainPrefix      *string         `json:"domainPrefix,omitempty"`
	ServiceTemplate   *corev1.Service `json:"serviceTemplate,omitempty"`
	HTTPRouteTemplate *RouteTemplate  `json:"httpRouteTemplate,omitempty"`
}

type RouteTemplate struct {
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              map[string]any `json:"spec"`
}

type Egress struct {
	Areas []Area `json:"areas,omitempty"`
}

type Area struct {
	VNI   int32            `json:"vni"`
	Pools []Pool           `json:"pools,omitempty"`
	ACL   []map[string]any `json:"acl,omitempty"`
	DNAT  []map[string]any `json:"dnat,omitempty"`
	// Omitting routes enables a single Pool as the default; [] disables it.
	Routes *[]map[string]any `json:"routes,omitempty"`
}

type Pool struct {
	Name           string `json:"name"`
	MaxConnections int64  `json:"maxConnections,omitempty"`
}

type WorkerSetStatus struct {
	ActiveOperationID  string             `json:"activeOperationID,omitempty"`
	ActiveWorker       string             `json:"activeWorker,omitempty"`
	ObservedGeneration int64              `json:"observedGeneration,omitempty"`
	Replicas           int32              `json:"replicas"`
	ReadyReplicas      int32              `json:"readyReplicas"`
	UpdatedReplicas    int32              `json:"updatedReplicas,omitempty"`
	Selector           string             `json:"selector,omitempty"`
	CurrentRevision    string             `json:"currentRevision,omitempty"`
	PreviousRevision   string             `json:"previousRevision,omitempty"`
	FromZero           bool               `json:"fromZero,omitempty"`
	UpdateRevision     string             `json:"updateRevision,omitempty"`
	AreasRevision      string             `json:"areasRevision,omitempty"`
	Conditions         []metav1.Condition `json:"conditions,omitempty"`
}

type Worker struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              WorkerSpec   `json:"spec"`
	Status            WorkerStatus `json:"status,omitempty"`
}

type WorkerSpec struct {
	Ordinal      int32  `json:"ordinal"`
	RevisionName string `json:"revisionName"`
	DesiredState string `json:"desiredState"`
}

// WorkerUpdate is a durable per-ordinal operation. A restarted controller
// must never reinterpret a request made for another execution or revision.
type WorkerUpdate struct {
	OperationID          string            `json:"operationID"`
	SourceRevision       string            `json:"sourceRevision"`
	TargetRevision       string            `json:"targetRevision"`
	SourcePodUID         types.UID         `json:"sourcePodUID,omitempty"`
	SourceDataGeneration string            `json:"sourceDataGeneration,omitempty"`
	TargetReplicas       int32             `json:"targetReplicas"`
	RequiredAction       string            `json:"requiredAction"`
	Actions              map[string]string `json:"actions,omitempty"`
	Phase                string            `json:"phase"`
	Shrink               bool              `json:"shrink,omitempty"`
	Maintenance          bool              `json:"maintenance,omitempty"`
	Renewal              bool              `json:"renewal,omitempty"`
	Confirmed            bool              `json:"confirmed,omitempty"`
	TargetGranted        bool              `json:"targetGranted,omitempty"`
	Committed            bool              `json:"committed,omitempty"`
	BootstrapPodUID      types.UID         `json:"bootstrapPodUID,omitempty"`
	Bootstrapped         bool              `json:"bootstrapped,omitempty"`
	Started              bool              `json:"started,omitempty"`
}

type WorkerStatus struct {
	Update               *WorkerUpdate               `json:"update,omitempty"`
	ActiveDataGeneration string                      `json:"activeDataGeneration,omitempty"`
	InitializingData     bool                        `json:"initializingData,omitempty"`
	DataImageDigest      string                      `json:"dataImageDigest,omitempty"`
	PreviousData         *DataIdentity               `json:"previousData,omitempty"`
	DataWriterUIDs       []types.UID                 `json:"dataWriterUIDs,omitempty"`
	LastOperationID      string                      `json:"lastOperationID,omitempty"`
	BootstrapRequired    bool                        `json:"bootstrapRequired,omitempty"`
	PermitIssued         bool                        `json:"permitIssued,omitempty"`
	ReceiptPending       bool                        `json:"receiptPending,omitempty"`
	SealedPodUID         types.UID                   `json:"sealedPodUID,omitempty"`
	PodHash              string                      `json:"podHash,omitempty"`
	ContainerID          string                      `json:"containerID,omitempty"`
	QualifiedPodUID      types.UID                   `json:"qualifiedPodUID,omitempty"`
	AuthorizedPodUID     types.UID                   `json:"authorizedPodUID,omitempty"`
	StoppedPodUID        types.UID                   `json:"stoppedPodUID,omitempty"`
	DataVolumeUID        types.UID                   `json:"dataVolumeUID,omitempty"`
	DataBindingUID       types.UID                   `json:"dataBindingUID,omitempty"`
	DataKeyUID           types.UID                   `json:"dataKeyUID,omitempty"`
	ObservedGeneration   int64                       `json:"observedGeneration,omitempty"`
	CurrentRevision      string                      `json:"currentRevision,omitempty"`
	PodRef               *corev1.ObjectReference     `json:"podRef,omitempty"`
	NodeName             string                      `json:"nodeName,omitempty"`
	NodeUID              types.UID                   `json:"nodeUID,omitempty"`
	DataClaimName        string                      `json:"dataClaimName,omitempty"`
	DataClaimUID         types.UID                   `json:"dataClaimUID,omitempty"`
	Resources            corev1.ResourceRequirements `json:"resources,omitempty"`
	Allocatable          corev1.ResourceList         `json:"allocatable,omitempty"`
	API                  EndpointStatus              `json:"api,omitempty"`
	Proxy                EndpointStatus              `json:"proxy,omitempty"`
	RemovingRoutes       map[string]types.UID        `json:"removingRoutes,omitempty"`
	Egress               EgressStatus                `json:"egress,omitempty"`
	Conditions           []metav1.Condition          `json:"conditions,omitempty"`
}

type EndpointStatus struct {
	Address     string `json:"address,omitempty"`
	ServiceName string `json:"serviceName,omitempty"`
	Hostname    string `json:"hostname,omitempty"`
	RouteName   string `json:"routeName,omitempty"`
}

type EgressStatus struct {
	TransitGatewayIP     string  `json:"transitGatewayIP,omitempty"`
	VNIs                 []int32 `json:"vnis,omitempty"`
	AppliedAreasRevision string  `json:"appliedAreasRevision,omitempty"`
}
