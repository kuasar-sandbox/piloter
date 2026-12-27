// SPDX-License-Identifier: Apache-2.0

package render

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"strings"

	"go.yaml.in/yaml/v3"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Pilot owns the retained database, service listeners and management socket.
// Changing the database path inside the same PVC would silently reopen an
// empty worker. Other native configuration remains the image's responsibility.
const (
	configSocket   = "/run/sandbox/node-ctl.socket"
	runRoot        = "/run/sandbox"
	baseRoot       = "/var/lib/node-infra/sandbox"
	dbPath         = baseRoot + "/node-ctl.db"
	manifestConfig = "/etc/node-infra/manifest.yaml"
)

var sitePaths = map[string]map[string]string{
	"conductor.yaml": {
		"paths.run_root":             runRoot,
		"paths.base_root":            baseRoot,
		"paths.db_path":              dbPath,
		"paths.config_socket":        configSocket,
		"manifest_config":            manifestConfig,
		"cluster.node_link.endpoint": "",
		"encryption_key":             "",
	},
	"proxy.yaml": {
		"config_socket":  configSocket,
		"paths.run_root": runRoot,
	},
	"telemetry.yaml": {"config_socket": configSocket},
}

func ValidateSite(files map[string][]byte) error {
	for name, data := range files {
		if err := validateFile(name, data); err != nil {
			return err
		}
	}
	return nil
}

func validateFile(name string, data []byte) error {
	// YAML errors can include credentials. Report only filename and field.
	var doc map[string]any
	d := yaml.NewDecoder(bytes.NewReader(data))
	if d.Decode(&doc) != nil || doc == nil || d.Decode(new(any)) != io.EOF {
		return fmt.Errorf("site %s: expected a single YAML mapping with unique keys", name)
	}
	for key, required := range sitePaths[name] {
		val, found, err := unstructured.NestedString(doc, strings.Split(key, ".")...)
		if err != nil || found && val != required {
			return fmt.Errorf("site %s: %s conflicts with Worker storage or runtime settings", name, key)
		}
	}
	if name == "proxy.yaml" {
		listen, found, err := unstructured.NestedString(doc, "data_listen")
		if err != nil || found && !podListener(listen, "3001") {
			return fmt.Errorf("site proxy.yaml: data_listen must expose port 3001 on the Pod network")
		}
	}
	return nil
}

func podListener(addr, port string) bool {
	host, p, err := net.SplitHostPort(addr)
	return err == nil && p == port && (host == "" || net.ParseIP(host).IsUnspecified())
}
