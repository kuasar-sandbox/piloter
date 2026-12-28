// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"

	"github.com/google/go-containerregistry/pkg/name"
)

// Compare manifest identities, so that offline registries can mirror an
// approved build without changing its compatibility contract.
func (g *group) verifyImage(pin string) error {
	selected, err := name.NewDigest(pin)
	if err != nil {
		return err
	}
	for _, ref := range append([]string{g.Defaults.Image}, g.CompatibleImages...) {
		d, err := name.NewDigest(ref)
		if err == nil && d.DigestStr() == selected.DigestStr() {
			return nil
		}
	}
	return fmt.Errorf("worker image %s has no approved CRI/maintenance compatibility record", pin)
}
