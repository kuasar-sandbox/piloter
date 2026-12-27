// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"strings"
	"testing"
	"time"

	"github.com/kuasar-sandbox/piloter/internal/management"
)

func TestQualifiedImage(t *testing.T) {
	c := &Controller{}
	digest := "@sha256:" + strings.Repeat("a", 64)
	c.Defaults.Image = "registry.example.com/node-infra" + digest
	g := group{scope: scope{Controller: c}}
	if err := g.verifyImage("mirror.example.com/infra" + digest); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{"registry.example.com/node-infra:v0.4.0", "registry.example.com/node-infra@sha256:" + strings.Repeat("b", 64)} {
		if g.verifyImage(ref) == nil {
			t.Fatalf("unapproved image %q", ref)
		}
	}
}

func TestCertificateDeadline(t *testing.T) {
	data, err := management.Credentials()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if expiresSoon(data["tls.crt"], now) || !expiresSoon(data["tls.crt"], now.AddDate(2, 0, -26)) {
		t.Fatal("expected renewal during final 30 days")
	}
}
