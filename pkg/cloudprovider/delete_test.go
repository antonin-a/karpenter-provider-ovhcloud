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
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"

	"github.com/ovh/karpenter-provider-ovhcloud/pkg/apis/v1alpha1"
	ovhclient "github.com/ovh/karpenter-provider-ovhcloud/pkg/client"
)

// fakeMKS stands in for the MKS node-pool API: each pool's status by ID, and
// a pool that isn't there answers 404. A DELETE is accepted and leaves the
// pool DELETING, as MKS does until the pool's instance is gone.
type fakeMKS struct {
	mu        sync.Mutex
	pools     map[string]ovhclient.NodePool
	deletes   int
	listFails bool
	// getFails: a pool GET fails; deleteAnswers: a pool DELETE answers this status instead.
	getFails      bool
	deleteAnswers int
}

func (f *fakeMKS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.URL.Path == "/auth/time":
		fmt.Fprint(w, time.Now().Unix())
	case strings.HasSuffix(r.URL.Path, "/nodepool") && r.Method == http.MethodGet:
		if f.listFails {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"message":"the API is having a moment"}`)
			return
		}
		out := []ovhclient.NodePool{}
		for _, p := range f.pools {
			out = append(out, p)
		}
		_ = json.NewEncoder(w).Encode(out)
	case strings.Contains(r.URL.Path, "/nodepool/"):
		id := path.Base(r.URL.Path)
		pool, ok := f.pools[id]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprintf(w, `{"message":"node pool %s does not exist"}`, id)
			return
		}
		switch r.Method {
		case http.MethodGet:
			if f.getFails {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"message":"the API is having a moment"}`)
				return
			}
			_ = json.NewEncoder(w).Encode(pool)
		case http.MethodDelete:
			f.deletes++
			if f.deleteAnswers != 0 {
				w.WriteHeader(f.deleteAnswers)
				fmt.Fprint(w, `{"message":"no"}`)
				return
			}
			pool.Status = "DELETING"
			f.pools[id] = pool
			fmt.Fprint(w, "null")
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	default:
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"message":"no such path"}`)
	}
}

func newDeleteFixture(t *testing.T, pools ...ovhclient.NodePool) (*CloudProvider, *fakeMKS) {
	t.Helper()
	fake := &fakeMKS{pools: map[string]ovhclient.NodePool{}}
	for _, p := range pools {
		fake.pools[p.ID] = p
	}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	c, err := ovhclient.NewOVHClient(&ovhclient.Credentials{
		Endpoint: srv.URL, ApplicationKey: "ak", ApplicationSecret: "as", ConsumerKey: "ck",
	}, "project", "kube", "US-EAST-VA-1")
	if err != nil {
		t.Fatal(err)
	}
	c.WithRetryConfig(ovhclient.RetryConfig{MaxRetries: 0})
	return NewCloudProvider(context.Background(), nil, c, nil), fake
}

func claim(name, poolID string) *v1.NodeClaim {
	nc := &v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{}}}
	if poolID != "" {
		nc.Annotations[v1alpha1.AnnotationOVHPoolID] = poolID
	}
	return nc
}

// Karpenter keeps calling Delete until it returns NodeClaimNotFound, and then
// lets the NodeClaim go. A pool MKS has accepted a DELETE for still has its
// instance, and bills, until the pool is gone (it can stay DELETING for most
// of an hour), so Delete reports the claim gone only once the pool answers 404.
func TestDeleteTriggersThePoolsDeleteAndWaitsForIt(t *testing.T) {
	cp, fake := newDeleteFixture(t, ovhclient.NodePool{ID: "p1", Name: "karpenter-a", Status: "READY"})

	err := cp.Delete(context.Background(), claim("a", "p1"))

	if err != nil {
		t.Fatalf("Delete = %v, want nil while the pool is still being deleted", err)
	}
	if fake.deletes != 1 {
		t.Fatalf("DELETE sent %d times, want 1", fake.deletes)
	}
}

func TestDeleteSendsNoSecondDeleteWhileThePoolIsDeleting(t *testing.T) {
	cp, fake := newDeleteFixture(t, ovhclient.NodePool{ID: "p1", Name: "karpenter-a", Status: "DELETING"})

	err := cp.Delete(context.Background(), claim("a", "p1"))

	if err != nil {
		t.Fatalf("Delete = %v, want nil while the pool is still being deleted", err)
	}
	if fake.deletes != 0 {
		t.Fatalf("DELETE sent %d times, want 0", fake.deletes)
	}
}

func TestDeleteReportsTheClaimGoneOnceThePoolIs(t *testing.T) {
	cp, fake := newDeleteFixture(t)

	err := cp.Delete(context.Background(), claim("a", "p1"))

	if !cloudprovider.IsNodeClaimNotFoundError(err) {
		t.Fatalf("Delete = %v, want NodeClaimNotFound for a pool that answers 404", err)
	}
	if fake.deletes != 0 {
		t.Fatalf("DELETE sent %d times, want 0", fake.deletes)
	}
}

func TestDeleteFindsAnUnannotatedClaimsPoolByName(t *testing.T) {
	cp, fake := newDeleteFixture(t, ovhclient.NodePool{ID: "p1", Name: PoolNamePrefix + "a", Status: "READY"})

	err := cp.Delete(context.Background(), claim("a", ""))

	if err != nil {
		t.Fatalf("Delete = %v, want nil while the pool is still being deleted", err)
	}
	if fake.deletes != 1 {
		t.Fatalf("DELETE sent %d times, want 1", fake.deletes)
	}
}

func TestDeleteReportsAnUnannotatedClaimGoneWhenNoPoolHasItsName(t *testing.T) {
	cp, _ := newDeleteFixture(t, ovhclient.NodePool{ID: "p9", Name: PoolNamePrefix + "other", Status: "READY"})

	err := cp.Delete(context.Background(), claim("a", ""))

	if !cloudprovider.IsNodeClaimNotFoundError(err) {
		t.Fatalf("Delete = %v, want NodeClaimNotFound when no pool has the claim's name", err)
	}
}

// A failed list says nothing about the pool: reporting the claim gone would
// drop it while its pool, and its instance, may still be there.
func TestDeleteFailsRatherThanReportTheClaimGoneWhenThePoolsCantBeListed(t *testing.T) {
	cp, fake := newDeleteFixture(t, ovhclient.NodePool{ID: "p1", Name: PoolNamePrefix + "a", Status: "READY"})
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
	cp, fake := newDeleteFixture(t, ovhclient.NodePool{ID: "p1", Name: "karpenter-a", Status: "READY"})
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
	cp, fake := newDeleteFixture(t, ovhclient.NodePool{ID: "p1", Name: "karpenter-a", Status: "READY"})
	fake.deleteAnswers = http.StatusNotFound

	err := cp.Delete(context.Background(), claim("a", "p1"))

	if !cloudprovider.IsNodeClaimNotFoundError(err) {
		t.Fatalf("Delete = %v, want NodeClaimNotFound", err)
	}
}

func TestDeleteFailsWhenTheDeleteIsRefused(t *testing.T) {
	cp, fake := newDeleteFixture(t, ovhclient.NodePool{ID: "p1", Name: "karpenter-a", Status: "READY"})
	fake.deleteAnswers = http.StatusForbidden

	err := cp.Delete(context.Background(), claim("a", "p1"))

	if err == nil || cloudprovider.IsNodeClaimNotFoundError(err) {
		t.Fatalf("Delete = %v, want an error that isn't NodeClaimNotFound", err)
	}
}
