// SPDX-License-Identifier: Apache-2.0

package render

import (
	"strings"
	"testing"

	v "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/yaml"
)

func TestInvalidCandidate(t *testing.T) {
	for _, spec := range []string{
		"template: {spec: {initContainers: [{name: setup}]}}",
		"template: {spec: {containers: [{name: missing-image}]}}",
		"template: {spec: {containers: [{name: worker, securityContext: {readOnlyRootFilesystem: true}}]}}",
		"template: {spec: {containers: [{name: worker, volumeMounts: [{name: missing, mountPath: /extra}]}]}}",
		"template: {spec: {containers: [{name: worker, volumeDevices: [{name: missing, devicePath: /dev/data}]}]}}",
		"template: {spec: {volumes: [{name: other, emptyDir: {}}, {name: other, emptyDir: {}}]}}",
		"template: {spec: {volumes: [{name: other, persistentVolumeClaim: {claimName: data-01234567-0123-4123-8123-0123456789ab-1}}]}}",
		"template: {spec: {containers: [{name: worker, ports: [{containerPort: 70000}]}]}}",
		"volumeClaimTemplate: {spec: {}}",
		"volumeClaimTemplate: {spec: {accessModes: [ReadWriteOnce], resources: {requests: {storage: 1Gi}}, dataSource: {kind: PersistentVolumeClaim, name: old}}}",
		"volumeClaimTemplate: {spec: {accessModes: [ReadWriteOnce], resources: {requests: {storage: 1Gi}}, dataSourceRef: {kind: VolumeSnapshot, name: old}}}",
		"volumeClaimTemplate: {spec: {accessModes: [ReadOnlyMany], resources: {requests: {storage: 1Gi}}}}",
		"volumeClaimTemplate: {spec: {accessModes: [ReadWriteOnce], resources: {requests: {storage: 0}}}}",
		"volumeClaimTemplate: {spec: {accessModes: [ReadWriteOncePod, ReadWriteMany], resources: {requests: {storage: 1Gi}}}}",
		"api: {serviceTemplate: {spec: {ports: [{name: other, port: 3000}]}}}",
		"api: {serviceTemplate: {spec: {ports: [{name: other, port: 1234, targetPort: 70000}]}}}",
		"api: {serviceTemplate: {spec: {ports: [{name: other, port: 1234, targetPort: missing}]}}}",
		"api: {serviceTemplate: {spec: {ports: [{name: other, port: 1234, protocol: OTHER}]}}}",
		"proxy: {domainSuffix: example.com, httpRouteTemplate: {spec: {parentRefs: [{name: gw}], hostnames: [other.example.com]}}}",
	} {
		s := sample()
		if err := yaml.Unmarshal([]byte(spec), &s.Spec); err != nil {
			t.Fatal(err)
		}
		if err := Validate(s, defaults()); err == nil {
			t.Errorf("accepted %s", spec)
		}
	}
}

func TestCandidateDefaultsAndExtensions(t *testing.T) {
	s := sample()
	err := yaml.Unmarshal([]byte(`
volumeClaimTemplate:
  spec: {accessModes: [ReadWriteOnce], resources: {requests: {storage: 200Gi}}}
template:
  spec:
    volumes: [{name: logs, persistentVolumeClaim: {claimName: data-logs}}]
    containers:
      - name: metrics
        image: metrics:v1
        ports: [{name: scrape, containerPort: 8000}]
        volumeMounts: [{name: logs, mountPath: /logs}]
`), &s.Spec)
	if err != nil {
		t.Fatal(err)
	}
	s.Spec.API.ServiceTemplate = &v.Service{Spec: v.ServiceSpec{
		Ports: []v.ServicePort{{Name: "metrics", Port: 8000, TargetPort: intstr.FromString("scrape")}},
	}}
	plan(t, s, defaults())
}

func TestHighestOrdinalCannotSpecifySharedBackend(t *testing.T) {
	s := routeSet()
	n := int32(2)
	s.Spec.Replicas = &n
	s.Spec.API.HTTPRouteTemplate.Spec["rules"] = []any{map[string]any{"backendRefs": []any{
		map[string]any{"name": "lab-1-api", "port": 3000},
	}}}
	if Validate(s, defaults()) == nil {
		t.Fatal("fixed backend for ordinal 1 cannot serve ordinal 0")
	}
}

func TestSiteStorageAndListeners(t *testing.T) {
	for _, file := range []struct{ name, body string }{
		{"conductor.yaml", "paths: {base_root: /tmp/state}"},
		{"conductor.yaml", "paths: {db_path: /var/lib/node-infra/empty.db}"},
		{"conductor.yaml", "paths: {config_socket: /run/other}"},
		{"conductor.yaml", "cluster: {node_link: {endpoint: 'cluster:7000'}}"},
		{"conductor.yaml", "encryption_key: DO_NOT_DISCLOSE"},
		{"proxy.yaml", "config_socket: /tmp/other.sock"},
		{"proxy.yaml", "data_listen: '0.0.0.0:3000'"},
		{"proxy.yaml", "data_listen: '127.0.0.1:3001'"},
		{"telemetry.yaml", "config_socket: /tmp/other.sock"},
		{"vswitch.yaml", "a: 1\na: 2"},
		{"manifest.yaml", "a: 1\n---\nkey: DO_NOT_DISCLOSE"},
		{"manifest.yaml", "key: [DO_NOT_DISCLOSE"},
	} {
		err := validateFile(file.name, []byte(file.body))
		if err == nil || strings.Contains(err.Error(), "DO_NOT_DISCLOSE") {
			t.Errorf("bad validation for %s: %v", file.name, err)
		}
	}
	d := defaults()
	d.Conductor = []byte("paths: {db_path: /var/lib/node-infra/sandbox/node-ctl.db, config_socket: /run/sandbox/node-ctl.socket}")
	plan(t, sample(), d)
}

func TestGenerationStorageNames(t *testing.T) {
	const uid = "01234567-0123-4123-8123-0123456789ab"
	for _, suffix := range []string{"", "-1234567890abcdef12345678"} {
		slot := uid + "-0" + suffix
		for _, name := range []string{"data-" + slot, "bound-" + slot, "bound-" + slot + "-history", "bound-" + slot + "-retired"} {
			if StorageOwner(name) != uid {
				t.Fatal("generation escaped storage protection", name)
			}
		}
	}
}
