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
	stderrors "errors"
	"fmt"
	"hash/fnv"
	"math"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/awslabs/operatorpkg/status"
	"github.com/ovh/go-ovh/ovh"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/ovh/karpenter-provider-ovhcloud/pkg/apis/v1alpha1"
	ovhclient "github.com/ovh/karpenter-provider-ovhcloud/pkg/client"
	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/scheduling"
)

// CloudProvider implements the Karpenter CloudProvider interface for OVHcloud MKS
type CloudProvider struct {
	kubeClient    client.Client
	ovhClient     *ovhclient.OVHClient
	pricingClient *ovhclient.PricingClient
	instanceTypes []*cloudprovider.InstanceType

	// Mutex for pool operations
	mu sync.RWMutex

	// launchPoll is how often a launch reads its pool's node (10 s if zero)
	launchPoll time.Duration

	// Lazily-built map of OpenStack flavor UUID -> friendly flavor name.
	// Some MKS versions report a node's flavor as its OpenStack UUID instead
	// of the friendly name (field report by @geertvandeweyer, PR #1); NodeClaim
	// labels must use the friendly name to match InstanceType names.
	flavorUUIDOnce sync.Once
	flavorUUIDMap  map[string]string
}

// resolveFlavorName translates an OpenStack flavor UUID into its friendly name
// when needed; friendly names pass through unchanged.
func (c *CloudProvider) resolveFlavorName(ctx context.Context, raw string) string {
	if len(raw) != 36 || strings.Count(raw, "-") != 4 {
		return raw // already a friendly name (b3-8, c3-16, ...)
	}
	c.flavorUUIDOnce.Do(func() {
		c.flavorUUIDMap = map[string]string{}
		novaFlavors, err := c.ovhClient.ListNovaFlavors(ctx, c.ovhClient.GetRegion())
		if err != nil {
			log.FromContext(ctx).Error(err, "cannot build flavor UUID map; UUID-labeled nodes will keep raw flavor ids")
			return
		}
		for _, nf := range novaFlavors {
			if nf.ID != "" && nf.Name != "" {
				c.flavorUUIDMap[nf.ID] = nf.Name
			}
		}
	})
	if name, ok := c.flavorUUIDMap[raw]; ok {
		return name
	}
	return raw
}

// NewCloudProvider creates a new OVHcloud CloudProvider
func NewCloudProvider(ctx context.Context, kubeClient client.Client, ovhClient *ovhclient.OVHClient, instanceTypes []*cloudprovider.InstanceType) *CloudProvider {
	return &CloudProvider{
		kubeClient:    kubeClient,
		ovhClient:     ovhClient,
		pricingClient: ovhclient.NewPricingClient("FR"), // Default to FR subsidiary
		instanceTypes: instanceTypes,
	}
}

// NewCloudProviderWithPricing creates a new OVHcloud CloudProvider with custom pricing client
func NewCloudProviderWithPricing(ctx context.Context, kubeClient client.Client, ovhClient *ovhclient.OVHClient, pricingClient *ovhclient.PricingClient, instanceTypes []*cloudprovider.InstanceType) *CloudProvider {
	return &CloudProvider{
		kubeClient:    kubeClient,
		ovhClient:     ovhClient,
		pricingClient: pricingClient,
		instanceTypes: instanceTypes,
	}
}

// Create launches a NodeClaim by creating or scaling up an OVH Node Pool
func (c *CloudProvider) Create(ctx context.Context, nodeClaim *v1.NodeClaim) (*v1.NodeClaim, error) {
	logger := log.FromContext(ctx)
	startTime := time.Now()

	// Resolve NodeClass
	nodeClass, err := c.resolveNodeClass(ctx, nodeClaim)
	if err != nil {
		if errors.IsNotFound(err) {
			RecordNodeProvisioning("unknown", "unknown", "error")
			return nil, cloudprovider.NewInsufficientCapacityError(fmt.Errorf("resolving node class: %w", err))
		}
		RecordNodeProvisioning("unknown", "unknown", "error")
		return nil, fmt.Errorf("resolving node class: %w", err)
	}

	// Check if NodeClass is ready
	if readyCondition := nodeClass.StatusConditions().Get(status.ConditionReady); readyCondition.IsFalse() {
		RecordNodeProvisioning("unknown", "unknown", "nodeclass_not_ready")
		return nil, cloudprovider.NewNodeClassNotReadyError(stderrors.New(readyCondition.Message))
	}

	// Determine flavor and zone from requirements
	flavor, err := c.selectFlavor(nodeClaim)
	if err != nil {
		RecordNodeProvisioning("unknown", "unknown", "no_flavor")
		return nil, fmt.Errorf("selecting flavor: %w", err)
	}

	zone := c.selectZone(nodeClaim)
	poolName := c.poolNameForClaim(nodeClaim)

	logger.Info("Creating node", "flavor", flavor, "zone", zone, "poolName", poolName)

	// One NodeClaim maps to exactly one single-node pool
	pool, err := c.createPoolForClaim(ctx, poolName, flavor, zone, nodeClass, nodeClaim)
	if err != nil {
		RecordNodeProvisioning(flavor, zone, "pool_error")
		return nil, err
	}

	// The pool is dedicated to this claim: its single node is ours
	node, err := c.waitForNewNode(ctx, pool.ID, map[string]bool{})
	if err != nil {
		// The pool stays behind; the pool garbage collector deletes it once
		// no NodeClaim references it.
		if cloudprovider.IsInsufficientCapacityError(err) {
			RecordNodeProvisioning(flavor, zone, "insufficient_capacity")
		} else {
			RecordNodeProvisioning(flavor, zone, "timeout")
		}
		return nil, fmt.Errorf("waiting for new node: %w", err)
	}

	// Record successful provisioning metrics
	duration := time.Since(startTime).Seconds()
	RecordNodeProvisioning(flavor, zone, "success")
	RecordNodeProvisioningDuration(flavor, zone, duration)

	logger.Info("Node created", "nodeID", node.ID, "nodeName", node.Name, "poolID", pool.ID, "durationSeconds", duration)

	// Build the response NodeClaim
	instanceType, _ := c.getInstanceType(flavor)
	created := nodeClaim.DeepCopy()
	// Use OpenStack instance ID format to match what OVH MKS sets on nodes
	created.Status.ProviderID = fmt.Sprintf("%s%s", ProviderPrefix, node.InstanceID)
	created.Status.Capacity = c.getCapacityForFlavor(instanceType)
	created.Status.Allocatable = c.getAllocatableForFlavor(instanceType)

	// Add annotations for tracking
	if created.Annotations == nil {
		created.Annotations = make(map[string]string)
	}
	created.Annotations[v1alpha1.AnnotationOVHPoolID] = pool.ID
	created.Annotations[v1alpha1.AnnotationOVHNodeID] = node.ID
	created.Annotations[v1alpha1.AnnotationOVHNodeName] = node.Name

	// Add labels. Karpenter core never stamps well-known labels itself
	// (Requirements.Labels() skips them): the CloudProvider MUST resolve them
	// here, or any NodePool requirement on arch/os marks every NodeClaim
	// RequirementsDrifted and core replaces nodes in a loop.
	if created.Labels == nil {
		created.Labels = make(map[string]string)
	}
	for k, v := range wellKnownLabelsFor(flavor, zone) {
		created.Labels[k] = v
	}

	return created, nil
}

// gpuFlavorsEnabled gates GPU flavors behind an explicit opt-in.
// GPU pool creation on MKS takes 40 to 80 minutes (measured 2026-09-16,
// GRA11, all four families), far beyond Karpenter core's non-configurable
// 15-minute registration timeout: claims are killed and replaced in a loop,
// spawning expensive GPU pools that cannot be deleted while INSTALLING.
// Until the platform or upstream constraints move, GPU flavors are excluded
// from instance types by default so no NodePool can trigger that churn.
func gpuFlavorsEnabled() bool {
	return os.Getenv("OVH_ENABLE_GPU_FLAVORS") == "true"
}

// isGen2Flavor reports whether a flavor belongs to the gen2 families
// (b2-*, c2-*, r2-*, d2-*, ...): the only generation supporting monthly
// billing. Gen3+ instances are hourly-billed and discounted through Savings
// Plans instead; the MKS API rejects monthlyBilled for them.
func isGen2Flavor(name string) bool {
	dash := strings.Index(name, "-")
	return dash >= 2 && name[dash-1] == '2'
}

// effectiveMonthlyBilled resolves the monthly-billing setting that can
// actually be applied to a pool of the given flavor.
func effectiveMonthlyBilled(nodeClass *v1alpha1.OVHNodeClass, flavor string) bool {
	return nodeClass.Spec.MonthlyBilled && isGen2Flavor(flavor)
}

// wellKnownLabelsFor returns the well-known node labels the provider resolves
// for a given flavor and zone. All MKS flavors are linux/amd64 today.
func wellKnownLabelsFor(flavor, zone string) map[string]string {
	return map[string]string{
		corev1.LabelInstanceTypeStable: flavor,
		corev1.LabelTopologyZone:       zone,
		v1.CapacityTypeLabelKey:        v1.CapacityTypeOnDemand,
		corev1.LabelArchStable:         v1.ArchitectureAmd64,
		corev1.LabelOSStable:           string(corev1.Linux),
	}
}

// Delete removes a NodeClaim by deleting its dedicated single-node pool.
// The pool-per-NodeClaim mapping makes this a strict 1:1 operation: no
// scale-down arithmetic, no ambiguity about which node OVH removes.
func (c *CloudProvider) Delete(ctx context.Context, nodeClaim *v1.NodeClaim) error {
	logger := log.FromContext(ctx)
	startTime := time.Now()

	poolID := nodeClaim.Annotations[v1alpha1.AnnotationOVHPoolID]
	if poolID == "" {
		// Fall back to resolving the pool by its deterministic name, so claims
		// that lost their annotation (e.g. created before a crash) still clean up
		pool, err := c.findPoolByName(ctx, c.poolNameForClaim(nodeClaim))
		if err != nil {
			RecordNodeDeletion("delete_error")
			return fmt.Errorf("finding the pool for claim %s: %w", nodeClaim.Name, err)
		}
		if pool == nil {
			RecordNodeDeletion("no_pool_id")
			return cloudprovider.NewNodeClaimNotFoundError(fmt.Errorf("no pool found for claim %s", nodeClaim.Name))
		}
		poolID = pool.ID
	}

	// The claim is gone only once its pool is. MKS accepts a pool DELETE at
	// once, but the pool's instance runs, and bills, until the pool leaves
	// DELETING, which can take most of an hour. Karpenter calls Delete again
	// until it returns NodeClaimNotFound, so return nil until then.
	pool, err := c.ovhClient.GetNodePool(ctx, poolID)
	if err != nil {
		if isNotFoundErr(err) {
			return cloudprovider.NewNodeClaimNotFoundError(fmt.Errorf("pool %s is gone: %w", poolID, err))
		}
		RecordNodeDeletion("delete_error")
		return fmt.Errorf("getting pool %s: %w", poolID, err)
	}
	if pool.Status == "DELETING" {
		logger.V(1).Info("Waiting for the node pool to be deleted", "poolID", poolID, "nodeClaim", nodeClaim.Name)
		return nil
	}

	logger.Info("Deleting node pool for claim", "poolID", poolID, "nodeClaim", nodeClaim.Name)

	if err := c.ovhClient.DeleteNodePool(ctx, poolID); err != nil {
		if isNotFoundErr(err) {
			RecordNodeDeletion("pool_not_found")
			return cloudprovider.NewNodeClaimNotFoundError(fmt.Errorf("pool already deleted: %w", err))
		}
		// MKS can refuse to delete a pool that is still installing. Karpenter
		// calls Delete again every 5 s while it returns nil, so the DELETE is
		// sent again until MKS takes it, instead of failing into error backoff.
		if ovhclient.IsInstallingRefusal(err) {
			logger.V(1).Info("The node pool is still installing; deleting it again shortly", "poolID", poolID, "nodeClaim", nodeClaim.Name)
			return nil
		}
		RecordNodeDeletion("delete_error")
		RecordPoolOperation("delete", "error")
		return fmt.Errorf("deleting pool: %w", err)
	}
	RecordPoolOperation("delete", "success")

	duration := time.Since(startTime).Seconds()
	RecordNodeDeletion("success")
	RecordNodeDeletionDuration(duration)

	// Deletion triggered; the next call reports the claim gone once the pool is.
	return nil
}

// findPoolByName returns the Karpenter-managed pool with the given name, nil if
// there is none, or the error that kept the pools from being listed
func (c *CloudProvider) findPoolByName(ctx context.Context, name string) (*ovhclient.NodePool, error) {
	pools, err := c.ovhClient.ListNodePools(ctx)
	if err != nil {
		return nil, err
	}
	for i := range pools {
		if pools[i].Name == name {
			return &pools[i], nil
		}
	}
	return nil, nil
}

// isNotFoundErr reports whether err is the OVHcloud API answering 404. It
// reads the HTTP code: matching "404" or "not found" in the message also took
// other errors for a resource that's gone, and that decides whether Get, List
// and Delete report a NodeClaim gone.
func isNotFoundErr(err error) bool {
	var apiErr *ovh.APIError
	return stderrors.As(err, &apiErr) && apiErr.Code == http.StatusNotFound
}

// Get retrieves a NodeClaim by provider ID
func (c *CloudProvider) Get(ctx context.Context, providerID string) (*v1.NodeClaim, error) {
	// Parse providerID: openstack:///{instanceId}
	instanceID := strings.TrimPrefix(providerID, ProviderPrefix)
	if instanceID == "" || instanceID == providerID {
		return nil, cloudprovider.NewNodeClaimNotFoundError(fmt.Errorf("invalid provider ID format: %s", providerID))
	}

	// Search all Karpenter pools for the node with this instanceId. An API
	// error says nothing about the instance, so it is returned as one, never
	// as NodeClaimNotFound: Karpenter skips the drain of a NotReady node whose
	// instance is reported gone.
	pools, err := c.ovhClient.ListNodePools(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing pools: %w", err)
	}

	for _, pool := range pools {
		if !strings.HasPrefix(pool.Name, PoolNamePrefix) {
			continue
		}

		nodes, err := c.ovhClient.ListPoolNodes(ctx, pool.ID)
		if isNotFoundErr(err) {
			continue // the pool went after the list
		}
		if err != nil {
			return nil, fmt.Errorf("listing the nodes of pool %s: %w", pool.ID, err)
		}

		for _, node := range nodes {
			if node.InstanceID == instanceID {
				return c.nodeToNodeClaim(&node, &pool)
			}
		}
	}

	return nil, cloudprovider.NewNodeClaimNotFoundError(fmt.Errorf("node not found"))
}

// List retrieves all Karpenter-managed NodeClaims
func (c *CloudProvider) List(ctx context.Context) ([]*v1.NodeClaim, error) {
	pools, err := c.ovhClient.ListNodePools(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing pools: %w", err)
	}

	var nodeClaims []*v1.NodeClaim
	for _, pool := range pools {
		// Only list Karpenter-managed pools
		if !strings.HasPrefix(pool.Name, PoolNamePrefix) {
			continue
		}

		// Karpenter's garbage collection deletes every registered NodeClaim
		// whose instance List leaves out, so a pool whose nodes can't be read
		// fails the List rather than drop them.
		nodes, err := c.ovhClient.ListPoolNodes(ctx, pool.ID)
		if isNotFoundErr(err) {
			continue // the pool went after the list
		}
		if err != nil {
			return nil, fmt.Errorf("listing the nodes of pool %s: %w", pool.ID, err)
		}

		for _, node := range nodes {
			nc, err := c.nodeToNodeClaim(&node, &pool)
			if err != nil {
				continue
			}
			nodeClaims = append(nodeClaims, nc)
		}
	}

	return nodeClaims, nil
}

// GetInstanceTypes returns available instance types
func (c *CloudProvider) GetInstanceTypes(ctx context.Context, nodePool *v1.NodePool) ([]*cloudprovider.InstanceType, error) {
	SetInstanceTypesAvailable(len(c.instanceTypes))
	return c.instanceTypes, nil
}

// IsDrifted checks if a NodeClaim has drifted from its NodeClass
// This is called by Karpenter core to determine if a node should be replaced
// Note: Karpenter core also performs its own drift detection (RequirementsDrifted)
// by comparing NodeClaim requirements against the node's actual labels
func (c *CloudProvider) IsDrifted(ctx context.Context, nodeClaim *v1.NodeClaim) (cloudprovider.DriftReason, error) {
	logger := log.FromContext(ctx)

	nodeClass, err := c.resolveNodeClass(ctx, nodeClaim)
	if err != nil {
		// If we can't resolve the NodeClass, don't report drift
		// This avoids false positives during NodeClass creation/deletion
		logger.V(1).Info("Cannot resolve NodeClass for drift detection", "nodeClaim", nodeClaim.Name, "error", err)
		return "", nil
	}

	poolID := nodeClaim.Annotations[v1alpha1.AnnotationOVHPoolID]
	if poolID == "" {
		// No pool ID means this NodeClaim was created before pool tracking
		// Don't report drift to avoid unnecessary replacements
		logger.V(1).Info("No pool ID annotation for drift detection", "nodeClaim", nodeClaim.Name)
		return "", nil
	}

	pool, err := c.ovhClient.GetNodePool(ctx, poolID)
	if err != nil {
		// Pool might have been deleted or API error
		// Don't report drift on transient errors
		logger.V(1).Info("Cannot get pool for drift detection", "poolID", poolID, "error", err)
		return "", nil
	}

	// Check monthly billing drift against the EFFECTIVE desired value: monthly
	// billing only exists on gen2 flavors (gen3+ uses Savings Plans and the MKS
	// API rejects monthlyBilled for them, "monthly billing not supported yet").
	// Comparing against the raw spec would mark every gen3 NodeClaim of a
	// monthlyBilled NodeClass as drifted, recreating the replacement loop.
	desiredMonthly := effectiveMonthlyBilled(nodeClass, nodeClaim.Labels[corev1.LabelInstanceTypeStable])
	if pool.MonthlyBilled != desiredMonthly {
		logger.Info("Drift detected: MonthlyBillingChanged",
			"nodeClaim", nodeClaim.Name,
			"pool", pool.Name,
			"poolMonthlyBilled", pool.MonthlyBilled,
			"desiredMonthlyBilled", desiredMonthly)
		RecordDriftDetection("MonthlyBillingChanged")
		return "MonthlyBillingChanged", nil
	}

	// Check anti-affinity drift
	// This is a placement configuration that can't be changed on existing pools
	if pool.AntiAffinity != nodeClass.Spec.AntiAffinity {
		logger.Info("Drift detected: AntiAffinityChanged",
			"nodeClaim", nodeClaim.Name,
			"pool", pool.Name,
			"poolAntiAffinity", pool.AntiAffinity,
			"nodeClassAntiAffinity", nodeClass.Spec.AntiAffinity)
		RecordDriftDetection("AntiAffinityChanged")
		return "AntiAffinityChanged", nil
	}

	// No OVHcloud-specific drift detected
	// Note: Karpenter core may still detect RequirementsDrifted if node labels
	// don't match the NodeClaim requirements. This is expected behavior when
	// MKS doesn't apply all the labels we request in the pool template.
	return "", nil
}

// Name returns the provider name
func (c *CloudProvider) Name() string {
	return "ovhcloud"
}

// GetSupportedNodeClasses returns the supported NodeClass types
func (c *CloudProvider) GetSupportedNodeClasses() []status.Object {
	return []status.Object{&v1alpha1.OVHNodeClass{}}
}

// RepairPolicies returns the repair policies for unhealthy nodes
func (c *CloudProvider) RepairPolicies() []cloudprovider.RepairPolicy {
	return []cloudprovider.RepairPolicy{
		{
			ConditionType:      corev1.NodeReady,
			ConditionStatus:    corev1.ConditionFalse,
			TolerationDuration: 10 * time.Minute,
		},
		{
			ConditionType:      corev1.NodeReady,
			ConditionStatus:    corev1.ConditionUnknown,
			TolerationDuration: 10 * time.Minute,
		},
	}
}

// Helper methods

func (c *CloudProvider) resolveNodeClass(ctx context.Context, nodeClaim *v1.NodeClaim) (*v1alpha1.OVHNodeClass, error) {
	nodeClass := &v1alpha1.OVHNodeClass{}
	if err := c.kubeClient.Get(ctx, types.NamespacedName{Name: nodeClaim.Spec.NodeClassRef.Name}, nodeClass); err != nil {
		return nil, err
	}
	return nodeClass, nil
}

// poolNameForClaim derives the dedicated pool name for a NodeClaim.
// The mapping is one NodeClaim to one single-node pool, so the pool carries
// the claim's name: karpenter-{nodeclaim-name}. Names longer than
// MaxPoolNameLength are truncated with a hash suffix to stay unique while
// keeping node hostnames within limits.
func (c *CloudProvider) poolNameForClaim(nodeClaim *v1.NodeClaim) string {
	name := PoolNamePrefix + strings.ToLower(nodeClaim.Name)
	if len(name) <= MaxPoolNameLength {
		return name
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(nodeClaim.Name))
	suffix := fmt.Sprintf("-%08x", h.Sum32())
	return name[:MaxPoolNameLength-len(suffix)] + suffix
}

// selectFlavor picks the CHEAPEST flavor among the NodeClaim's instance-type
// requirement values. Requirement values are an unordered set (they arrive
// lexicographically: "b3-16" sorts before "b3-8"), so taking Values[0] launches
// an oversized node that consolidation immediately replaces, wasting a full
// node create/delete cycle per provisioning.
func (c *CloudProvider) selectFlavor(nodeClaim *v1.NodeClaim) (string, error) {
	var candidates []string
	for _, req := range nodeClaim.Spec.Requirements {
		if req.Key == corev1.LabelInstanceTypeStable && len(req.Values) > 0 {
			candidates = req.Values
			break
		}
	}
	if len(candidates) == 0 {
		return "", fmt.Errorf("no instance type requirement found")
	}

	best := ""
	bestPrice := math.MaxFloat64
	for _, name := range candidates {
		it, err := c.getInstanceType(name)
		if err != nil {
			continue // unknown flavor in this region
		}
		price := math.MaxFloat64
		for _, o := range it.Offerings {
			if o.Available && o.Price < price {
				price = o.Price
			}
		}
		if price < bestPrice {
			bestPrice = price
			best = name
		}
	}
	if best == "" {
		// None of the requested flavors is known here: keep the previous
		// behavior as a last resort rather than failing the launch
		return candidates[0], nil
	}
	return best, nil
}

func (c *CloudProvider) selectZone(nodeClaim *v1.NodeClaim) string {
	for _, req := range nodeClaim.Spec.Requirements {
		if req.Key == corev1.LabelTopologyZone && len(req.Values) > 0 {
			return req.Values[0]
		}
	}
	return c.defaultZone()
}

// defaultZone is the zone of a node whose zone nothing names: the first the
// region's nodes come up in (OVHClient.LoadZones), as the node will report it.
func (c *CloudProvider) defaultZone() string {
	if zones := c.ovhClient.Zones(); len(zones) > 0 {
		return zones[0]
	}
	return ""
}

// createPoolForClaim creates the dedicated single-node pool backing a NodeClaim.
// Creations are serialized (mutex) to avoid bursty quota churn; a pool that
// already exists with the claim's name is reused (crash recovery).
func (c *CloudProvider) createPoolForClaim(ctx context.Context, poolName, flavor, zone string, nodeClass *v1alpha1.OVHNodeClass, nodeClaim *v1.NodeClaim) (*ovhclient.NodePool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	// Idempotency: reuse a leftover pool from an interrupted Create
	if pool, err := c.findPoolByName(ctx, poolName); err == nil && pool != nil {
		return pool, nil
	}

	monthly := effectiveMonthlyBilled(nodeClass, flavor)
	if nodeClass.Spec.MonthlyBilled && !monthly {
		log.FromContext(ctx).Info("Ignoring monthlyBilled for non-gen2 flavor: gen3+ instances are billed hourly and discounted through Savings Plans (the MKS API rejects monthly billing for them)",
			"flavor", flavor, "nodeClass", nodeClass.Name)
	}

	req := &ovhclient.CreateNodePoolRequest{
		Name:          poolName,
		FlavorName:    flavor,
		DesiredNodes:  DefaultDesiredNodes,
		Autoscale:     false, // never enable the native autoscaler on Karpenter-managed pools
		MonthlyBilled: monthly,
		AntiAffinity:  nodeClass.Spec.AntiAffinity,
	}
	// A cluster in a region without availability zones refuses a pool that
	// names one, its own included.
	if zone != "" && zone != ovhclient.SingleZone {
		req.AvailabilityZones = []string{zone}
	}

	// Node labels applied by MKS at join time. Well-known labels must match
	// what Create() returns on the NodeClaim, or core detects RequirementsDrifted.
	labels := map[string]string{"managed-by": "karpenter"}
	for k, v := range wellKnownLabelsFor(flavor, zone) {
		labels[k] = v
	}
	if nodeClaim != nil && nodeClaim.Labels != nil {
		if nodePoolName, ok := nodeClaim.Labels[v1.NodePoolLabelKey]; ok {
			labels[v1.NodePoolLabelKey] = nodePoolName
		}
	}
	for k, v := range nodeClass.Spec.Tags {
		labels[k] = v
	}

	// Taints: only the claim's own taints. The Karpenter startup taint
	// (karpenter.sh/unregistered) MUST NOT go through the pool template: MKS
	// enforces the template continuously, so it re-adds the taint every time
	// Karpenter core removes it at registration, deadlocking initialization.
	// Without the startup taint, core still registers the node (with a warning
	// event); the bootstrap scheduling race is a documented trade-off until MKS
	// supports bootstrap-only taints.
	// The MKS API also requires a non-empty taint value (empty is legal in
	// Kubernetes): default to "true"; core re-syncs exact claim taints at
	// registration.
	taints := []corev1.Taint{}
	if nodeClaim != nil && nodeClaim.Spec.Taints != nil {
		for _, t := range nodeClaim.Spec.Taints {
			if t.Value == "" {
				t.Value = "true"
			}
			taints = append(taints, t)
		}
	}

	req.Template = &ovhclient.NodePoolTemplate{
		Metadata: ovhclient.NodePoolTemplateMetadata{
			Labels:      labels,
			Annotations: map[string]string{},
			Finalizers:  []string{},
		},
		Spec: ovhclient.NodePoolTemplateSpec{
			Taints: taints,
		},
	}

	pool, err := c.ovhClient.CreateNodePool(ctx, req)
	if err != nil && req.AvailabilityZones != nil && strings.Contains(err.Error(), "not multi-zone compatible") {
		// Single-zone MKS clusters reject the availabilityZones field (422).
		// Retry without it; the zone is still reflected in the node labels.
		// (Reported and fixed by @geertvandeweyer in PR #1.)
		req.AvailabilityZones = nil
		pool, err = c.ovhClient.CreateNodePool(ctx, req)
	}
	if err != nil {
		// Surface quota/capacity rejections as InsufficientCapacityError so
		// Karpenter core backs off and tries another instance type instead of
		// hot-looping pool creations (quota-reservation churn).
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "quota") || strings.Contains(msg, "capacity") || strings.Contains(msg, "403") || strings.Contains(msg, "409") {
			return nil, cloudprovider.NewInsufficientCapacityError(fmt.Errorf("creating pool: %w", err))
		}
		return nil, fmt.Errorf("creating pool: %w", err)
	}
	return pool, nil
}

// waitForNewNode waits for the pool's node to have an instance, and returns
// it as soon as it has one. Karpenter only needs the instance's provider ID
// from Create; the node's registration, which MKS reports READY minutes after
// the Kubernetes node is up, is Karpenter's to wait for (its registration
// timeout). A node MKS reports out of stock or over quota fails at once, as
// insufficient capacity, so Karpenter tries another offering instead of
// waiting out the timeout. So does a pool MKS reports READY with no node:
// MKS does that when it gets no instance (seen for GPU flavors out of stock,
// and for b3-8 on EU-WEST-PAR), and the node never comes.
func (c *CloudProvider) waitForNewNode(ctx context.Context, poolID string, existingNodeIDs map[string]bool) (*ovhclient.Node, error) {
	timeout := time.After(10 * time.Minute)
	poll := c.launchPoll
	if poll == 0 {
		poll = 10 * time.Second
	}
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	// Polls in a row that found the pool READY with no node
	readyEmpty := 0

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timeout:
			return nil, fmt.Errorf("timeout waiting for new node")
		case <-ticker.C:
			nodes, err := c.ovhClient.ListPoolNodes(ctx, poolID)
			if err != nil {
				continue
			}
			if len(nodes) == 0 {
				if pool, err := c.ovhClient.GetNodePool(ctx, poolID); err == nil && pool.Status == "READY" {
					readyEmpty++
				} else {
					readyEmpty = 0
				}
				if readyEmpty >= readyEmptyPolls {
					return nil, cloudprovider.NewInsufficientCapacityError(fmt.Errorf("pool %s is READY with no node: MKS got no instance for it", poolID))
				}
				continue
			}
			readyEmpty = 0
			for _, node := range nodes {
				// Only a node created for this NodeClaim, not one already there
				if existingNodeIDs[node.ID] {
					continue
				}
				if node, done, err := launchedNode(node); done {
					return node, err
				}
			}
		}
	}
}

// readyEmptyPolls is how many polls in a row must find a launch's pool READY
// with no node before the launch fails: a margin for a node list that lags
// the pool's status.
const readyEmptyPolls = 3

// launchedNode reads one poll of a new node: the node once it has an
// instance, an error once MKS reports it can't get one, or not done yet.
func launchedNode(node ovhclient.Node) (*ovhclient.Node, bool, error) {
	switch node.Status {
	case "FLAVOR_OUT_OF_STOCK_ERROR", "USER_QUOTA_ERROR":
		return nil, true, cloudprovider.NewInsufficientCapacityError(fmt.Errorf("node %s of flavor %s: %s", node.ID, node.Flavor, node.Status))
	case "ERROR", "USER_ERROR":
		return nil, true, fmt.Errorf("node %s of flavor %s: %s", node.ID, node.Flavor, node.Status)
	case "INSTALLING", "READY":
		if node.InstanceID != "" {
			return &node, true, nil
		}
	}
	return nil, false, nil
}

func (c *CloudProvider) getInstanceType(name string) (*cloudprovider.InstanceType, error) {
	it, found := lo.Find(c.instanceTypes, func(it *cloudprovider.InstanceType) bool {
		return it.Name == name
	})
	if !found {
		return nil, fmt.Errorf("instance type not found: %s", name)
	}
	return it, nil
}

func (c *CloudProvider) getCapacityForFlavor(instanceType *cloudprovider.InstanceType) corev1.ResourceList {
	if instanceType == nil {
		return corev1.ResourceList{}
	}
	return instanceType.Capacity
}

func (c *CloudProvider) getAllocatableForFlavor(instanceType *cloudprovider.InstanceType) corev1.ResourceList {
	if instanceType == nil {
		return corev1.ResourceList{}
	}
	return instanceType.Allocatable()
}

func (c *CloudProvider) nodeToNodeClaim(node *ovhclient.Node, pool *ovhclient.NodePool) (*v1.NodeClaim, error) {
	return &v1.NodeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name: node.Name,
			Annotations: map[string]string{
				v1alpha1.AnnotationOVHPoolID:   pool.ID,
				v1alpha1.AnnotationOVHNodeID:   node.ID,
				v1alpha1.AnnotationOVHNodeName: node.Name,
			},
			Labels: wellKnownLabelsFor(c.resolveFlavorName(context.Background(), node.Flavor), c.poolZone(pool)),
		},
		Status: v1.NodeClaimStatus{
			NodeName:   node.Name,
			ProviderID: fmt.Sprintf("%s%s", ProviderPrefix, node.InstanceID),
		},
	}, nil
}

// poolZone is the zone a pool's node reports: the pool's own availability zone
// in a 3-AZ region, the region's default zone otherwise. It reads the pool the
// caller already listed, so List and Get cost no extra API call per node.
func (c *CloudProvider) poolZone(pool *ovhclient.NodePool) string {
	if len(pool.AvailabilityZones) > 0 && pool.AvailabilityZones[0] != "" {
		return pool.AvailabilityZones[0]
	}
	return c.defaultZone()
}

// ConstructInstanceTypes builds instance types from OVH flavors (uses estimated pricing)
func ConstructInstanceTypes(ctx context.Context, ovhClient *ovhclient.OVHClient) ([]*cloudprovider.InstanceType, error) {
	return ConstructInstanceTypesWithPricing(ctx, ovhClient, nil)
}

// ConstructInstanceTypesWithPricing builds instance types from OVH capabilities API with real pricing
// Falls back to cluster-specific endpoint if capabilities API is not available
func ConstructInstanceTypesWithPricing(ctx context.Context, ovhClient *ovhclient.OVHClient, pricingClient *ovhclient.PricingClient) ([]*cloudprovider.InstanceType, error) {
	logger := log.FromContext(ctx)
	region := ovhClient.GetRegion()

	// Offerings are in the zones nodes report: Karpenter prices a node by its
	// labels against them, and repacks none it can't price.
	zones, err := ovhClient.LoadZones(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading the zones of region %s: %w", region, err)
	}
	logger.Info("Retrieved the region's zones", "region", region, "zones", zones)

	// Neither Kubernetes flavor endpoint (capabilities or cluster) exposes disk
	// sizes: only the Nova endpoint /cloud/project/{sn}/flavor does. Without it,
	// instance types advertise no ephemeral storage and pods requesting
	// ephemeral-storage are never provisionable.
	diskByName := map[string]int{}
	if novaFlavors, err := ovhClient.ListNovaFlavors(ctx, region); err == nil {
		for _, nf := range novaFlavors {
			if nf.Disk > 0 {
				diskByName[nf.Name] = nf.Disk
			}
		}
		logger.Info("Retrieved flavor disk sizes from Nova API", "count", len(diskByName))
	} else {
		logger.Error(err, "Cannot list Nova flavors (token may lack GET /cloud/project/*/flavor): instance types will advertise no ephemeral storage")
	}

	// Try capabilities API first (region-aware)
	capFlavors, err := ovhClient.ListKubeFlavors(ctx, region)
	if err == nil && len(capFlavors) > 0 {
		logger.Info("Retrieved flavors from OVH Capabilities API", "region", region, "count", len(capFlavors))
		return buildInstanceTypesFromCapabilities(ctx, capFlavors, region, zones, pricingClient, diskByName)
	}

	// Fallback to cluster-specific endpoint
	logger.Info("Capabilities API unavailable, falling back to cluster flavors", "error", err)

	flavors, err := ovhClient.ListFlavors(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing flavors: %w", err)
	}

	logger.Info("Retrieved flavors from cluster API", "count", len(flavors))

	return buildInstanceTypesFromClusterFlavors(ctx, flavors, region, zones, pricingClient, diskByName)
}

// buildInstanceTypesFromCapabilities builds instance types from capabilities API response
func buildInstanceTypesFromCapabilities(ctx context.Context, capFlavors []ovhclient.KubeFlavorCapability, region string, zones []string, pricingClient *ovhclient.PricingClient, diskByName map[string]int) ([]*cloudprovider.InstanceType, error) {
	var instanceTypes []*cloudprovider.InstanceType

	for _, capFlavor := range capFlavors {
		// Skip unavailable flavors or those without CPU info
		if capFlavor.State != "available" || capFlavor.VCPUs == 0 {
			continue
		}
		if capFlavor.GPUs > 0 && !gpuFlavorsEnabled() {
			continue
		}

		flavor := ovhclient.Flavor{
			Name:      capFlavor.Name,
			Category:  capFlavor.Category,
			VCPUs:     capFlavor.VCPUs,
			RAM:       capFlavor.RAM,
			Disk:      diskByName[capFlavor.Name],
			GPUs:      capFlavor.GPUs,
			Available: true,
			State:     capFlavor.State,
		}

		instanceTypes = append(instanceTypes, buildInstanceType(ctx, flavor, region, zones, pricingClient))
	}

	return instanceTypes, nil
}

// buildInstanceTypesFromClusterFlavors builds instance types from cluster-specific flavors endpoint
func buildInstanceTypesFromClusterFlavors(ctx context.Context, flavors []ovhclient.Flavor, region string, zones []string, pricingClient *ovhclient.PricingClient, diskByName map[string]int) ([]*cloudprovider.InstanceType, error) {
	var instanceTypes []*cloudprovider.InstanceType

	for _, flavor := range flavors {
		// Skip flavors without CPU info
		if flavor.VCPUs == 0 {
			continue
		}
		if flavor.GPUs > 0 && !gpuFlavorsEnabled() {
			continue
		}
		if flavor.Disk == 0 {
			flavor.Disk = diskByName[flavor.Name]
		}
		instanceTypes = append(instanceTypes, buildInstanceType(ctx, flavor, region, zones, pricingClient))
	}

	return instanceTypes, nil
}

// buildInstanceType creates a single InstanceType from a Flavor.
// Per the official schema (cloud.kube.Flavor), RAM is in GB on BOTH the
// capabilities and cluster flavor endpoints. Disk comes from the Nova endpoint
// (merged upstream into flavor.Disk); 0 means unknown.
func buildInstanceType(ctx context.Context, flavor ovhclient.Flavor, region string, zones []string, pricingClient *ovhclient.PricingClient) *cloudprovider.InstanceType {
	// Build requirements including GPU if present
	requirements := scheduling.NewRequirements(
		scheduling.NewRequirement(corev1.LabelInstanceTypeStable, corev1.NodeSelectorOpIn, flavor.Name),
		scheduling.NewRequirement(corev1.LabelArchStable, corev1.NodeSelectorOpIn, v1.ArchitectureAmd64),
		scheduling.NewRequirement(corev1.LabelOSStable, corev1.NodeSelectorOpIn, string(corev1.Linux)),
		scheduling.NewRequirement(v1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, v1.CapacityTypeOnDemand),
		scheduling.NewRequirement(v1alpha1.LabelInstanceCategory, corev1.NodeSelectorOpIn, flavor.Category),
	)
	// The zones it is offered in. Karpenter builds a topology spread's zone
	// domains from instance-type and NodePool requirements only (karpenter
	// v1.8.2 buildDomainGroups): without this, a zone spread is unsatisfiable
	// unless the NodePool lists the zones itself.
	if len(zones) > 0 {
		requirements.Add(scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, zones...))
	}

	// RAM is in GB on all kube flavor endpoints (cloud.kube.Flavor schema)
	ramMiB := int64(flavor.RAM) * 1024

	capacity := corev1.ResourceList{
		corev1.ResourceCPU:              resource.MustParse(fmt.Sprintf("%d", flavor.VCPUs)),
		corev1.ResourceMemory:           mksNodeMemoryCapacity(ramMiB),
		corev1.ResourcePods:             resource.MustParse("110"),
		corev1.ResourceEphemeralStorage: resource.MustParse(fmt.Sprintf("%dGi", flavor.Disk)),
	}

	// Add GPU resources if present
	if flavor.GPUs > 0 {
		capacity[corev1.ResourceName("nvidia.com/gpu")] = resource.MustParse(fmt.Sprintf("%d", flavor.GPUs))
	}

	return &cloudprovider.InstanceType{
		Name:         flavor.Name,
		Requirements: requirements,
		Capacity:     capacity,
		Offerings:    buildOfferingsWithPricing(ctx, flavor, region, zones, pricingClient),
		Overhead:     mksOverhead(flavor.VCPUs, flavor.Disk),
	}
}

// vmMemoryOverheadPercent is the share of flavor RAM consumed before the
// kubelet even reports capacity (kernel, firmware, page tables). Observed on
// b3-8: flavor 8192Mi vs node capacity 7752Mi, i.e. ~5.4%. Erring slightly
// high is safe (scheduler underestimates); erring low causes provisioning
// oscillation (a flavor is picked, the pods don't fit, a bigger one replaces it).
const vmMemoryOverheadPercent = 0.055

// mksNodeMemoryCapacity converts a flavor's advertised RAM into the memory
// capacity the node will actually report.
func mksNodeMemoryCapacity(ramMiB int64) resource.Quantity {
	usable := int64(float64(ramMiB) * (1 - vmMemoryOverheadPercent))
	return resource.MustParse(fmt.Sprintf("%dMi", usable))
}

// mksOverhead models the resources MKS reserves on every node
// (docs: "Reserved resources per node"), validated against live nodes:
//   - CPU: 15% of the first core + 0.5% of every core (b3-8: 150m+10m=160m, exact)
//   - Memory: fixed 1590 MB kube-reserved + 250Mi eviction threshold
//     (b3-8: 1840Mi observed, exact)
//   - Ephemeral storage: log10(diskGB)*10 GB + 10% of disk
func mksOverhead(vcpus, diskGB int) *cloudprovider.InstanceTypeOverhead {
	cpuMilli := 150 + 5*int64(vcpus)
	storageGB := int64(0)
	if diskGB > 0 {
		storageGB = int64(math.Log10(float64(diskGB))*10 + float64(diskGB)*0.10)
	}
	return &cloudprovider.InstanceTypeOverhead{
		KubeReserved: corev1.ResourceList{
			corev1.ResourceCPU:              *resource.NewMilliQuantity(cpuMilli, resource.DecimalSI),
			corev1.ResourceMemory:           resource.MustParse("1590Mi"),
			corev1.ResourceEphemeralStorage: *resource.NewQuantity(storageGB*1024*1024*1024, resource.BinarySI),
		},
		EvictionThreshold: corev1.ResourceList{
			corev1.ResourceMemory: resource.MustParse("250Mi"),
		},
	}
}

// estimatePrice estimates the hourly price for a flavor
// This is a rough estimate; real pricing should come from OVH API
func estimatePrice(flavor ovhclient.Flavor) float64 {
	// Rough estimate: $0.02 per vCPU + $0.005 per GiB RAM
	cpuPrice := float64(flavor.VCPUs) * 0.02
	ramPrice := float64(flavor.RAM) * 0.005 // RAM in GB

	// Add GPU pricing if present
	if flavor.GPUs > 0 {
		// Rough estimate: $0.50 per GPU hour
		cpuPrice += float64(flavor.GPUs) * 0.50
	}

	return cpuPrice + ramPrice
}

// buildOfferingsWithPricing creates offerings for a flavor with real or estimated pricing, one in each zone
// nodes come up in (OVHClient.LoadZones)
func buildOfferingsWithPricing(ctx context.Context, flavor ovhclient.Flavor, region string, zones []string, pricingClient *ovhclient.PricingClient) cloudprovider.Offerings {
	var offerings cloudprovider.Offerings
	for _, zone := range zones {
		// Get price from pricing client or use estimation
		var price float64
		if pricingClient != nil {
			var err error
			price, err = pricingClient.GetFlavorPrice(ctx, flavor.Name, region)
			if err != nil {
				price = estimatePrice(flavor)
			}
		} else {
			price = estimatePrice(flavor)
		}

		offerings = append(offerings, &cloudprovider.Offering{
			Requirements: scheduling.NewRequirements(
				scheduling.NewRequirement(v1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, v1.CapacityTypeOnDemand),
				scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, zone),
			),
			Price:     price,
			Available: true,
		})
	}

	return offerings
}
