/*
Copyright 2026 Markus Kohn.

SPDX-License-Identifier: AGPL-3.0-or-later
*/

package chart

import (
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
)

// The build Job stays off the game server node (no placement, with resources); the verification
// test pod runs there (spec §6.3).
func TestBuildAndVerifyPlacement(t *testing.T) {
	controllerArgs := func(t *testing.T, valuesFiles ...string) []string {
		t.Helper()
		var controller appsv1.Deployment
		into(t, mustFind(t, render(t, "spawnpoint", valuesFiles...), "Deployment", "spawnpoint-controller"), &controller)
		return controller.Spec.Template.Spec.Containers[0].Args
	}
	t.Run("defaults", func(t *testing.T) {
		args := controllerArgs(t, chartDir+"/ci/prod-values.yaml")
		for _, want := range []string{
			"--build-tolerations=",
			"--build-cpu-request=500m",
			"--build-memory-request=1Gi",
			"--build-memory-limit=2Gi",
			"--verify-node-selector=sxcs.de/workload=gameserver",
			"--verify-tolerations=sxcs.de/workload=gameserver:NoSchedule",
		} {
			if !slices.Contains(args, want) {
				t.Errorf("controller args lack %s: %v", want, args)
			}
		}
		for _, a := range args {
			if strings.HasPrefix(a, "--build-node-selector") || strings.HasPrefix(a, "--build-cpu-limit") {
				t.Errorf("unexpected default %s", a)
			}
		}
	})
	t.Run("overrides", func(t *testing.T) {
		args := controllerArgs(t, chartDir+"/ci/prod-values.yaml", writeValues(t, `
controller:
  build:
    nodeSelector: {pool: builds}
    tolerations: ["sxcs.de/workload=gameserver:NoSchedule"]
    resources: {requests: {cpu: "1", memory: 2Gi}, limits: {cpu: "4", memory: 4Gi}}
  verify:
    nodeSelector: null
    tolerations: []
`))
		for _, want := range []string{
			"--build-node-selector=pool=builds",
			"--build-tolerations=sxcs.de/workload=gameserver:NoSchedule",
			"--build-cpu-request=1",
			"--build-memory-request=2Gi",
			"--build-memory-limit=4Gi",
			"--build-cpu-limit=4",
			"--verify-node-selector=",
			"--verify-tolerations=",
		} {
			if !slices.Contains(args, want) {
				t.Errorf("controller args lack %s: %v", want, args)
			}
		}
	})
}
