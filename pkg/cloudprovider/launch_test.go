/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package ovhcloud

import (
	"testing"

	"sigs.k8s.io/karpenter/pkg/cloudprovider"

	ovhclient "github.com/ovh/karpenter-provider-ovhcloud/pkg/client"
)

func TestLaunchedNode(t *testing.T) {
	for _, tc := range []struct {
		status, instanceID string
		wantDone, wantNode bool
		wantICE            bool
	}{
		// Karpenter needs the instance's provider ID: a node is launched once it has an instance, READY or not.
		{"INSTALLING", "", false, false, false},
		{"INSTALLING", "i-1", true, true, false},
		{"READY", "i-1", true, true, false},
		// MKS can't get an instance: Karpenter must try another offering at once, not after the timeout.
		{"FLAVOR_OUT_OF_STOCK_ERROR", "", true, false, true},
		{"USER_QUOTA_ERROR", "", true, false, true},
		{"ERROR", "i-1", true, false, false},
		{"USER_ERROR", "", true, false, false},
		// Anything else: keep waiting.
		{"UNKNOWN", "i-1", false, false, false},
	} {
		node, done, err := launchedNode(ovhclient.Node{ID: "n1", Flavor: "b3-8", Status: tc.status, InstanceID: tc.instanceID})
		if done != tc.wantDone || (node != nil) != tc.wantNode || cloudprovider.IsInsufficientCapacityError(err) != tc.wantICE {
			t.Errorf("%s with instance %q: node=%v done=%v err=%v; want done=%v node=%v insufficient capacity=%v",
				tc.status, tc.instanceID, node != nil, done, err, tc.wantDone, tc.wantNode, tc.wantICE)
		}
		if done && !tc.wantNode && err == nil {
			t.Errorf("%s: done without a node and without an error", tc.status)
		}
	}
}
