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
	"testing"

	"sigs.k8s.io/karpenter/pkg/cloudprovider"

	ovhclient "github.com/ovh/karpenter-provider-ovhcloud/pkg/client"
)

// Karpenter keeps calling Delete until it returns NodeClaimNotFound, and then
// lets the NodeClaim go. A pool MKS has accepted a DELETE for still has its
// instance, and bills, until the pool is gone (it can stay DELETING for most
// of an hour), so Delete reports the claim gone only once the pool answers 404.
func TestDeleteTriggersThePoolsDeleteAndWaitsForIt(t *testing.T) {
	cp, fake := newFixture(t, ovhclient.NodePool{ID: "p1", Name: "karpenter-a", Status: "READY"})

	err := cp.Delete(context.Background(), claim("a", "p1"))

	if err != nil {
		t.Fatalf("Delete = %v, want nil while the pool is still being deleted", err)
	}
	if fake.deletes != 1 {
		t.Fatalf("DELETE sent %d times, want 1", fake.deletes)
	}
}

func TestDeleteSendsNoSecondDeleteWhileThePoolIsDeleting(t *testing.T) {
	cp, fake := newFixture(t, ovhclient.NodePool{ID: "p1", Name: "karpenter-a", Status: "DELETING"})

	err := cp.Delete(context.Background(), claim("a", "p1"))

	if err != nil {
		t.Fatalf("Delete = %v, want nil while the pool is still being deleted", err)
	}
	if fake.deletes != 0 {
		t.Fatalf("DELETE sent %d times, want 0", fake.deletes)
	}
}

// MKS can refuse to delete a pool that is still installing (400
// IntegrityError). Delete returns nil, so Karpenter calls it again and the
// DELETE is retried, instead of failing into error backoff.
func TestDeleteRetriesWhenMKSRefusesAnInstallingPool(t *testing.T) {
	cp, fake := newFixture(t, ovhclient.NodePool{ID: "p1", Name: "karpenter-a", Status: "INSTALLING"})
	fake.deleteAnswers = http.StatusBadRequest
	fake.deleteMessage = "[IntegrityError] Cannot delete NodePool: NodePool status is INSTALLING"

	err := cp.Delete(context.Background(), claim("a", "p1"))

	if err != nil {
		t.Fatalf("Delete = %v, want nil while MKS refuses to delete the installing pool", err)
	}
	if fake.deletes != 1 {
		t.Fatalf("DELETE sent %d times, want 1", fake.deletes)
	}
}

// MKS doesn't always refuse: a pool stuck INSTALLING with a node in ERROR
// takes the DELETE (seen on EU-WEST-PAR, 2026-12-16). Waiting on the status
// would leave it, and its node, forever.
func TestDeleteSendsTheDeleteForAnInstallingPool(t *testing.T) {
	cp, fake := newFixture(t, ovhclient.NodePool{ID: "p1", Name: "karpenter-a", Status: "INSTALLING"})

	if err := cp.Delete(context.Background(), claim("a", "p1")); err != nil {
		t.Fatalf("Delete = %v, want nil", err)
	}
	if fake.deletes != 1 {
		t.Fatalf("DELETE sent %d times, want 1", fake.deletes)
	}
}

func TestDeleteFailsWhenAnotherBadRequestRefusesTheDelete(t *testing.T) {
	cp, fake := newFixture(t, ovhclient.NodePool{ID: "p1", Name: "karpenter-a", Status: "READY"})
	fake.deleteAnswers = http.StatusBadRequest

	if err := cp.Delete(context.Background(), claim("a", "p1")); err == nil {
		t.Fatal("Delete = nil, want the refusal as an error")
	}
}

func TestDeleteReportsTheClaimGoneOnceThePoolIs(t *testing.T) {
	cp, fake := newFixture(t)

	err := cp.Delete(context.Background(), claim("a", "p1"))

	if !cloudprovider.IsNodeClaimNotFoundError(err) {
		t.Fatalf("Delete = %v, want NodeClaimNotFound for a pool that answers 404", err)
	}
	if fake.deletes != 0 {
		t.Fatalf("DELETE sent %d times, want 0", fake.deletes)
	}
}

func TestDeleteFindsAnUnannotatedClaimsPoolByName(t *testing.T) {
	cp, fake := newFixture(t, ovhclient.NodePool{ID: "p1", Name: PoolNamePrefix + "a", Status: "READY"})

	err := cp.Delete(context.Background(), claim("a", ""))

	if err != nil {
		t.Fatalf("Delete = %v, want nil while the pool is still being deleted", err)
	}
	if fake.deletes != 1 {
		t.Fatalf("DELETE sent %d times, want 1", fake.deletes)
	}
}

func TestDeleteReportsAnUnannotatedClaimGoneWhenNoPoolHasItsName(t *testing.T) {
	cp, _ := newFixture(t, ovhclient.NodePool{ID: "p9", Name: PoolNamePrefix + "other", Status: "READY"})

	err := cp.Delete(context.Background(), claim("a", ""))

	if !cloudprovider.IsNodeClaimNotFoundError(err) {
		t.Fatalf("Delete = %v, want NodeClaimNotFound when no pool has the claim's name", err)
	}
}

// A failed list says nothing about the pool: reporting the claim gone would
// drop it while its pool, and its instance, may still be there.
func TestDeleteFailsRatherThanReportTheClaimGoneWhenThePoolsCantBeListed(t *testing.T) {
	cp, fake := newFixture(t, ovhclient.NodePool{ID: "p1", Name: PoolNamePrefix + "a", Status: "READY"})
	fake.listFails = true

	err := cp.Delete(context.Background(), claim("a", ""))

	if err == nil || cloudprovider.IsNodeClaimNotFoundError(err) {
		t.Fatalf("Delete = %v, want an error that isn't NodeClaimNotFound", err)
	}
	if fake.deletes != 0 {
		t.Fatalf("DELETE sent %d times, want 0", fake.deletes)
	}
}

func TestDeleteFailsRatherThanReportTheClaimGoneWhenThePoolCantBeRead(t *testing.T) {
	cp, fake := newFixture(t, ovhclient.NodePool{ID: "p1", Name: "karpenter-a", Status: "READY"})
	fake.getFails = true

	err := cp.Delete(context.Background(), claim("a", "p1"))

	if err == nil || cloudprovider.IsNodeClaimNotFoundError(err) {
		t.Fatalf("Delete = %v, want an error that isn't NodeClaimNotFound", err)
	}
	if fake.deletes != 0 {
		t.Fatalf("DELETE sent %d times, want 0", fake.deletes)
	}
}

// The pool went between the read and the DELETE.
func TestDeleteReportsTheClaimGoneWhenItsDeleteFindsNoPool(t *testing.T) {
	cp, fake := newFixture(t, ovhclient.NodePool{ID: "p1", Name: "karpenter-a", Status: "READY"})
	fake.deleteAnswers = http.StatusNotFound

	err := cp.Delete(context.Background(), claim("a", "p1"))

	if !cloudprovider.IsNodeClaimNotFoundError(err) {
		t.Fatalf("Delete = %v, want NodeClaimNotFound", err)
	}
}

func TestDeleteFailsWhenTheDeleteIsRefused(t *testing.T) {
	cp, fake := newFixture(t, ovhclient.NodePool{ID: "p1", Name: "karpenter-a", Status: "READY"})
	fake.deleteAnswers = http.StatusForbidden

	err := cp.Delete(context.Background(), claim("a", "p1"))

	if err == nil || cloudprovider.IsNodeClaimNotFoundError(err) {
		t.Fatalf("Delete = %v, want an error that isn't NodeClaimNotFound", err)
	}
}
