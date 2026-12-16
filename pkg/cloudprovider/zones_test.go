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

	corev1 "k8s.io/api/core/v1"
	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/scheduling"

	"github.com/ovh/karpenter-provider-ovhcloud/pkg/apis/v1alpha1"
	ovhclient "github.com/ovh/karpenter-provider-ovhcloud/pkg/client"
)

// The region API's answers: a region without availability zones, as US-EAST-VA-1 answers, and a 3-AZ region.
const (
	singleZoneRegion = `{"name":"US-EAST-VA-1","type":"region","availabilityZones":[]}`
	threeAZRegion    = `{"name":"EU-WEST-PAR","type":"region-3-az","availabilityZones":["eu-west-par-a","eu-west-par-b","eu-west-par-c"]}`
)

// The zone a node reports in a region without availability zones: OpenStack's default, which OVHcloud's cloud
// controller puts in its topology.kubernetes.io/zone label (every node of an MKS cluster in US-EAST-VA-1).
const singleZoneNodeZone = "nova"

var b38 = ovhclient.KubeFlavorCapability{Name: "b3-8", Category: "b", VCPUs: 2, RAM: 8, State: "available"}

func instanceType(t *testing.T, its []*cloudprovider.InstanceType, name string) *cloudprovider.InstanceType {
	t.Helper()
	for _, it := range its {
		if it.Name == name {
			return it
		}
	}
	t.Fatalf("no instance type %s", name)
	return nil
}

func offeringZones(it *cloudprovider.InstanceType) []string {
	var zones []string
	for _, o := range it.Offerings {
		zones = append(zones, o.Requirements.Get(corev1.LabelTopologyZone).Any())
	}
	sort.Strings(zones)
	return zones
}

func TestAnUnderusedNodeInASingleZoneRegionHasAPrice(t *testing.T) {
	// Karpenter prices a consolidation candidate by its node's labels against its instance type's offerings, and
	// abandons the round when none matches (getCandidatePrices, karpenter v1.8.2 disruption/consolidation.go). With
	// offerings in made-up zones, no underused node was ever repacked (US-EAST-VA-1, 2026-12-06).
	c, fake := newFixture(t)
	fake.region = singleZoneRegion
	fake.flavors = []ovhclient.KubeFlavorCapability{b38}

	its, err := ConstructInstanceTypes(context.Background(), c.ovhClient)
	if err != nil {
		t.Fatal(err)
	}

	it := instanceType(t, its, "b3-8")
	node := scheduling.NewLabelRequirements(map[string]string{
		corev1.LabelInstanceTypeStable: "b3-8",
		corev1.LabelTopologyZone:       singleZoneNodeZone,
		v1.CapacityTypeLabelKey:        v1.CapacityTypeOnDemand,
		corev1.LabelArchStable:         v1.ArchitectureAmd64,
		corev1.LabelOSStable:           string(corev1.Linux),
	})
	if len(it.Offerings.Compatible(node)) == 0 {
		t.Fatalf("no offering prices a b3-8 node in zone %q: offerings are in %v", singleZoneNodeZone, offeringZones(it))
	}
}

func TestA3AZRegionsOfferingsAreInItsZones(t *testing.T) {
	c, fake := newFixtureIn(t, "EU-WEST-PAR")
	fake.region = threeAZRegion
	fake.flavors = []ovhclient.KubeFlavorCapability{b38}

	its, err := ConstructInstanceTypes(context.Background(), c.ovhClient)
	if err != nil {
		t.Fatal(err)
	}

	got := offeringZones(instanceType(t, its, "b3-8"))
	want := []string{"eu-west-par-a", "eu-west-par-b", "eu-west-par-c"}
	if len(got) != len(want) {
		t.Fatalf("offerings are in %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("offerings are in %v, want %v", got, want)
		}
	}
}

func TestInstanceTypesAreNotBuiltWithoutTheRegionsZones(t *testing.T) {
	// A guessed zone is what broke consolidation: without the region's zones there are no instance types.
	c, fake := newFixture(t)
	fake.regionAnswer = http.StatusForbidden
	fake.flavors = []ovhclient.KubeFlavorCapability{b38}

	if its, err := ConstructInstanceTypes(context.Background(), c.ovhClient); err == nil {
		t.Fatalf("built %d instance types without the region's zones", len(its))
	}
}

func TestALaunchInASingleZoneRegionIsInTheZoneItsNodeReports(t *testing.T) {
	// A NodeClaim names no zone when its instance type's requirements name none: the provider picks one.
	// It must be the zone the node will report, and MKS must not be asked for it: a cluster in a region without
	// availability zones refuses a pool that names one (422, "not multi-zone compatible").
	c, fake := newFixture(t)
	fake.region = singleZoneRegion
	fake.flavors = []ovhclient.KubeFlavorCapability{b38}
	if _, err := ConstructInstanceTypes(context.Background(), c.ovhClient); err != nil {
		t.Fatal(err)
	}
	nc := claim("edge-x1", "")

	zone := c.selectZone(nc)
	if _, err := c.createPoolForClaim(context.Background(), "karpenter-edge-x1", "b3-8", zone, &v1alpha1.OVHNodeClass{}, nc); err != nil {
		t.Fatal(err)
	}

	if zone != singleZoneNodeZone {
		t.Errorf("the launch is labelled zone %q, its node reports %q", zone, singleZoneNodeZone)
	}
	for _, req := range fake.creates {
		if len(req.AvailabilityZones) > 0 {
			t.Errorf("a pool create named availability zones %v in a region without any", req.AvailabilityZones)
		}
	}
	if got := fake.creates[len(fake.creates)-1].Template.Metadata.Labels[corev1.LabelTopologyZone]; got != singleZoneNodeZone {
		t.Errorf("the pool labels its node zone %q, want %q", got, singleZoneNodeZone)
	}
}

func TestListLabelsEachNodeWithItsPoolsZone(t *testing.T) {
	// MKS returns a pool's zone as a list, availabilityZones. Reading a field it doesn't return labelled every node
	// of a 3-AZ cluster with the region's first zone, at the cost of one pool GET per node.
	c, fake := newFixtureIn(t, "EU-WEST-PAR",
		ovhclient.NodePool{ID: "p1", Name: PoolNamePrefix + "a", Status: "READY", AvailabilityZones: []string{"eu-west-par-a"}},
		ovhclient.NodePool{ID: "p2", Name: PoolNamePrefix + "b", Status: "READY", AvailabilityZones: []string{"eu-west-par-b"}},
	)
	fake.region = threeAZRegion
	if _, err := c.ovhClient.LoadZones(context.Background()); err != nil {
		t.Fatal(err)
	}
	fake.nodes["p1"] = []ovhclient.Node{{ID: "n1", Name: "a", InstanceID: "i-1", Status: "READY"}}
	fake.nodes["p2"] = []ovhclient.Node{{ID: "n2", Name: "b", InstanceID: "i-2", Status: "READY"}}

	ncs, err := c.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	got := map[string]string{}
	for _, nc := range ncs {
		got[nc.Status.ProviderID] = nc.Labels[corev1.LabelTopologyZone]
	}
	if got[ProviderPrefix+"i-1"] != "eu-west-par-a" || got[ProviderPrefix+"i-2"] != "eu-west-par-b" {
		t.Fatalf("zones by node = %v, want i-1 in eu-west-par-a and i-2 in eu-west-par-b", got)
	}
	if fake.poolGets != 0 {
		t.Errorf("List read %d pools one by one, want none: the pool list has their zones", fake.poolGets)
	}
}

func TestListLabelsANodeInASingleZoneRegionWithTheZoneItReports(t *testing.T) {
	c, fake := newFixture(t, ovhclient.NodePool{ID: "p1", Name: PoolNamePrefix + "a", Status: "READY"})
	fake.region = singleZoneRegion
	if _, err := c.ovhClient.LoadZones(context.Background()); err != nil {
		t.Fatal(err)
	}
	fake.nodes["p1"] = []ovhclient.Node{{ID: "n1", Name: "a", InstanceID: "i-1", Status: "READY"}}

	ncs, err := c.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	if len(ncs) != 1 || ncs[0].Labels[corev1.LabelTopologyZone] != singleZoneNodeZone {
		t.Fatalf("List = %v, want one NodeClaim in zone %q", ncs, singleZoneNodeZone)
	}
}

func TestInstanceTypesRequireTheZonesTheyAreOfferedIn(t *testing.T) {
	// Karpenter builds a topology spread's zone domains from instance-type and NodePool requirements only (karpenter
	// v1.8.2 buildDomainGroups). Without zones here, a zone spread stays pending unless the NodePool lists them.
	for _, tc := range []struct {
		region, answer string
		want           []string
	}{
		{"EU-WEST-PAR", threeAZRegion, []string{"eu-west-par-a", "eu-west-par-b", "eu-west-par-c"}},
		{"US-EAST-VA-1", singleZoneRegion, []string{singleZoneNodeZone}},
	} {
		c, fake := newFixtureIn(t, tc.region)
		fake.region = tc.answer
		fake.flavors = []ovhclient.KubeFlavorCapability{b38}

		its, err := ConstructInstanceTypes(context.Background(), c.ovhClient)
		if err != nil {
			t.Fatal(err)
		}

		got := instanceType(t, its, "b3-8").Requirements.Get(corev1.LabelTopologyZone).Values()
		sort.Strings(got)
		if !equal(got, tc.want) {
			t.Errorf("%s: b3-8 requires zones %v, want %v", tc.region, got, tc.want)
		}
	}
}
