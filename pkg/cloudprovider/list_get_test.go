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
	"context"
	"net/http"
	"sort"
	"testing"

	"sigs.k8s.io/karpenter/pkg/cloudprovider"

	ovhclient "github.com/ovh/karpenter-provider-ovhcloud/pkg/client"
)

// Two Karpenter pools with a node each, and a pool Karpenter doesn't manage.
func twoPools(t *testing.T) (*CloudProvider, *fakeMKS) {
	t.Helper()
	cp, fake := newFixture(t,
		ovhclient.NodePool{ID: "p1", Name: PoolNamePrefix + "a", Status: "READY"},
		ovhclient.NodePool{ID: "p2", Name: PoolNamePrefix + "b", Status: "READY"},
		ovhclient.NodePool{ID: "p3", Name: "system", Status: "READY"},
	)
	fake.nodes["p1"] = []ovhclient.Node{{ID: "n1", Name: "a", InstanceID: "i-1", Status: "READY"}}
	fake.nodes["p2"] = []ovhclient.Node{{ID: "n2", Name: "b", InstanceID: "i-2", Status: "READY"}}
	fake.nodes["p3"] = []ovhclient.Node{{ID: "n3", Name: "sys", InstanceID: "i-3", Status: "READY"}}
	return cp, fake
}

func providerIDs(t *testing.T, cp *CloudProvider) []string {
	t.Helper()
	ncs, err := cp.List(context.Background())
	if err != nil {
		t.Fatalf("List = %v", err)
	}
	var ids []string
	for _, nc := range ncs {
		ids = append(ids, nc.Status.ProviderID)
	}
	sort.Strings(ids)
	return ids
}

func TestListReturnsEveryKarpenterPoolsNodes(t *testing.T) {
	cp, _ := twoPools(t)

	got := providerIDs(t, cp)

	if want := []string{ProviderPrefix + "i-1", ProviderPrefix + "i-2"}; !equal(got, want) {
		t.Fatalf("List = %v, want %v", got, want)
	}
}

// Karpenter's garbage collection deletes every registered NodeClaim whose
// instance List leaves out. A pool whose nodes couldn't be read says nothing
// about them, so List fails, and nothing is collected until it can tell.
func TestListFailsRatherThanLeaveOutAPoolsNodesThatCantBeRead(t *testing.T) {
	cp, fake := twoPools(t)
	fake.nodesAnswer["p2"] = http.StatusBadRequest

	ncs, err := cp.List(context.Background())

	if err == nil {
		t.Fatalf("List = %d NodeClaims and no error, want an error", len(ncs))
	}
}

// A pool that went between the list and the read of its nodes has none.
func TestListLeavesOutAPoolThatWentAway(t *testing.T) {
	cp, fake := twoPools(t)
	fake.nodesAnswer["p2"] = http.StatusNotFound

	got := providerIDs(t, cp)

	if want := []string{ProviderPrefix + "i-1"}; !equal(got, want) {
		t.Fatalf("List = %v, want %v", got, want)
	}
}

func TestGetFindsTheInstancesNode(t *testing.T) {
	cp, _ := twoPools(t)

	nc, err := cp.Get(context.Background(), ProviderPrefix+"i-2")

	if err != nil || nc.Status.ProviderID != ProviderPrefix+"i-2" {
		t.Fatalf("Get = %v, %v; want the NodeClaim of i-2", nc, err)
	}
}

func TestGetReportsAnInstanceNoPoolHasAsNotFound(t *testing.T) {
	cp, _ := twoPools(t)

	_, err := cp.Get(context.Background(), ProviderPrefix+"i-9")

	if !cloudprovider.IsNodeClaimNotFoundError(err) {
		t.Fatalf("Get = %v, want NodeClaimNotFound", err)
	}
}

// Karpenter's node termination skips the drain of a NotReady node whose
// instance Get reports gone; an API error says nothing about the instance.
func TestGetFailsRatherThanReportTheInstanceGoneWhenThePoolsCantBeListed(t *testing.T) {
	cp, fake := twoPools(t)
	fake.listFails = true

	_, err := cp.Get(context.Background(), ProviderPrefix+"i-2")

	if err == nil || cloudprovider.IsNodeClaimNotFoundError(err) {
		t.Fatalf("Get = %v, want an error that isn't NodeClaimNotFound", err)
	}
}

func TestGetFailsRatherThanReportTheInstanceGoneWhenAPoolsNodesCantBeRead(t *testing.T) {
	cp, fake := twoPools(t)
	fake.nodesAnswer["p2"] = http.StatusBadRequest

	_, err := cp.Get(context.Background(), ProviderPrefix+"i-2")

	if err == nil || cloudprovider.IsNodeClaimNotFoundError(err) {
		t.Fatalf("Get = %v, want an error that isn't NodeClaimNotFound", err)
	}
}

func TestGetLooksPastAPoolThatWentAway(t *testing.T) {
	cp, fake := twoPools(t)
	fake.nodesAnswer["p1"] = http.StatusNotFound

	nc, err := cp.Get(context.Background(), ProviderPrefix+"i-2")

	if err != nil || nc.Status.ProviderID != ProviderPrefix+"i-2" {
		t.Fatalf("Get = %v, %v; want the NodeClaim of i-2", nc, err)
	}
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestListFailsWhenThePoolsCantBeListed(t *testing.T) {
	cp, fake := twoPools(t)
	fake.listFails = true

	ncs, err := cp.List(context.Background())

	if err == nil {
		t.Fatalf("List = %d NodeClaims and no error, want an error", len(ncs))
	}
}
