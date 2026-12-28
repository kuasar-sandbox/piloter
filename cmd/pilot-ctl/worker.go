// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	v1 "github.com/kuasar-sandbox/piloter/api/v1alpha1"
	m "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"
)

func workerAction(ctx context.Context, args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("usage: pilot-ctl worker drain|seal|retire|bootstrap NAME -n NAMESPACE --operation ID [--confirm]")
	}
	cmd, name := args[0], args[1]
	flags := flag.NewFlagSet("worker", flag.ContinueOnError)
	ns := flags.String("n", "", "Worker namespace")
	operation := flags.String("operation", "", "operation ID from Worker status")
	cfg := flags.String("kubeconfig", "", "path to kubeconfig")
	confirm := flags.Bool("confirm", false, "confirm business disposition or successful bootstrap")
	if err := flags.Parse(args[2:]); err != nil {
		return err
	}
	if flags.NArg() != 0 || *operation == "" || *ns == "" {
		return fmt.Errorf("namespace and current operation ID required")
	}
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	rules.ExplicitPath = *cfg
	config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{}).ClientConfig()
	if err != nil {
		return err
	}
	client, err := dynamic.NewForConfig(config)
	if err != nil {
		return err
	}
	api := client.Resource(schema.GroupVersionResource{Group: v1.Group, Version: v1.Version, Resource: "workers"}).Namespace(*ns)
	for {
		x, err := api.Get(ctx, name, m.GetOptions{})
		if err != nil {
			return err
		}
		var worker v1.Worker
		raw, err := json.Marshal(x)
		if err != nil {
			return err
		}
		if err = json.Unmarshal(raw, &worker); err != nil {
			return err
		}
		u := worker.Status.Update
		if u == nil || u.OperationID != *operation {
			return fmt.Errorf("operation is no longer active")
		}
		action := cmd
		if cmd == "retire" && u.Phase == "Drained" {
			action = "seal"
		}
		switch action {
		case "drain", "seal":
		case "retire", "bootstrap":
			if action == "retire" && u.Phase != "Sealed" || action == "bootstrap" && u.Phase != "WaitingForBootstrap" {
				return fmt.Errorf("cannot %s in phase %s", action, u.Phase)
			}
			fmt.Printf("%s/%s uid=%s operation=%s phase=%s pod=%s data=%s active=%s source=%s target=%s replicas=%d\n",
				*ns, name, x.GetUID(), u.OperationID, u.Phase, u.SourcePodUID, u.SourceDataGeneration, worker.Status.ActiveDataGeneration, u.SourceRevision, u.TargetRevision, u.TargetReplicas)
			if !*confirm {
				if action == "retire" {
					fmt.Println("Confirm disposition of all local business state, including paused sandboxes.")
				}
				if action == "bootstrap" {
					fmt.Println("Confirm provisioning and workload validation on the new generation.")
				}
				fmt.Printf("Type %s to confirm: ", *operation)
				var reply string
				if _, err = fmt.Fscanln(os.Stdin, &reply); err != nil || reply != *operation {
					return fmt.Errorf("confirmation withheld")
				}
			}
		default:
			return fmt.Errorf("unknown worker action %q", cmd)
		}
		value := action + ":" + *operation
		if x.GetAnnotations()["pilot.kuasar-sandbox.io/action"] != value {
			patch, _ := json.Marshal(map[string]any{"metadata": map[string]any{"uid": x.GetUID(), "resourceVersion": x.GetResourceVersion(), "annotations": map[string]string{"pilot.kuasar-sandbox.io/action": value}}})
			if _, err = api.Patch(ctx, name, types.MergePatchType, patch, m.PatchOptions{}); err != nil {
				return err
			}
		}
		if cmd == action {
			fmt.Println("Requested", value)
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}
