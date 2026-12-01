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
	// Each pool's nodes, and a pool whose node list answers this status instead.
	nodes       map[string][]ovhclient.Node
	nodesAnswer map[string]int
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
	case strings.HasSuffix(r.URL.Path, "/nodes") && r.Method == http.MethodGet:
		id := path.Base(path.Dir(r.URL.Path))
		if code := f.nodesAnswer[id]; code != 0 {
			w.WriteHeader(code)
			fmt.Fprint(w, `{"message":"no"}`)
			return
		}
		if _, ok := f.pools[id]; !ok {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprintf(w, `{"message":"node pool %s does not exist"}`, id)
			return
		}
		nodes := f.nodes[id]
		if nodes == nil {
			nodes = []ovhclient.Node{}
		}
		_ = json.NewEncoder(w).Encode(nodes)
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

func newFixture(t *testing.T, pools ...ovhclient.NodePool) (*CloudProvider, *fakeMKS) {
	t.Helper()
	fake := &fakeMKS{pools: map[string]ovhclient.NodePool{}, nodes: map[string][]ovhclient.Node{}, nodesAnswer: map[string]int{}}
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
