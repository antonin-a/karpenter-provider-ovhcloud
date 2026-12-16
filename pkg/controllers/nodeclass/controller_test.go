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

package nodeclass

import (
	"testing"

	"github.com/ovh/karpenter-provider-ovhcloud/pkg/apis/v1alpha1"
)

func validNodeClass() *v1alpha1.OVHNodeClass {
	return &v1alpha1.OVHNodeClass{Spec: v1alpha1.OVHNodeClassSpec{
		ServiceName: "0123456789abcdef0123456789abcdef",
		KubeID:      "kube",
		Region:      "EU-WEST-PAR",
	}}
}

func TestAnHourlyNodeClassIsValid(t *testing.T) {
	if err := NewController(nil).validateNodeClass(validNodeClass()); err != nil {
		t.Fatalf("validateNodeClass = %v, want nil", err)
	}
}

// A monthly node is billed for the whole month from the day it starts, and
// Karpenter can remove it after an hour: the NodeClass is refused, so no
// NodePool using it launches anything.
func TestAMonthlyBilledNodeClassIsRefused(t *testing.T) {
	nc := validNodeClass()
	nc.Spec.MonthlyBilled = true

	if err := NewController(nil).validateNodeClass(nc); err == nil {
		t.Fatal("validateNodeClass = nil for a monthlyBilled NodeClass, want an error")
	}
}
