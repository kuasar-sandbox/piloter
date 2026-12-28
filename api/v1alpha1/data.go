// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import "k8s.io/apimachinery/pkg/types"

// DataIdentity is the verified, released source of a pending replacement.
// Keep the exact binding and execution identities until the first permit
// commits the replacement. It contains no credential material.
type DataIdentity struct {
	Generation   string      `json:"generation"`
	Initializing bool        `json:"initializing,omitempty"`
	ImageDigest  string      `json:"imageDigest"`
	Revision     string      `json:"revision"`
	OperationID  string      `json:"operationID"`
	ClaimName    string      `json:"claimName"`
	ClaimUID     types.UID   `json:"claimUID"`
	VolumeUID    types.UID   `json:"volumeUID"`
	KeyUID       types.UID   `json:"keyUID"`
	BindingUID   types.UID   `json:"bindingUID"`
	PodUID       types.UID   `json:"podUID"`
	ContainerID  string      `json:"containerID"`
	NodeName     string      `json:"nodeName"`
	NodeUID      types.UID   `json:"nodeUID"`
	WriterUIDs   []types.UID `json:"writerUIDs,omitempty"`
}
