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

package store

import (
	"errors"
	"fmt"
	"iter"
	"maps"
	"slices"
	"sync"

	"github.com/go-logr/logr"
	"github.com/kubernetes-sigs/dra-driver-cpu/pkg/checkpoint"
	"github.com/kubernetes-sigs/dra-driver-cpu/pkg/cpuinfo"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/cpuset"
)

var (
	ErrClaimAlreadyBound = errors.New("claim is already bound")
	ErrClaimCPUMismatch  = errors.New("claim cpuset does not match the prepared allocation")
	ErrUnknownClaim      = errors.New("claim is not prepared by this driver")
	ErrEmptyClaimList    = errors.New("claim list is empty")
)

// wholeClaimRequestKey is the request key representing an entire claim
// (used for v0.3.x upgrades where DRA_CPUSET_<uid> has no request suffix).
const wholeClaimRequestKey = ""

// ClaimAlreadyBoundError reports that a claim or request is already bound.
type ClaimAlreadyBoundError struct {
	ClaimUID      types.UID
	PodUID        types.UID
	ContainerName string
	Request       string
}

func (err ClaimAlreadyBoundError) Error() string {
	if err.ContainerName == "" {
		return fmt.Sprintf("claimUID %q is already bound to pod %q", err.ClaimUID, err.PodUID)
	}
	if err.Request == wholeClaimRequestKey {
		return fmt.Sprintf("claimUID %q is already bound to pod %q container %q", err.ClaimUID, err.PodUID, err.ContainerName)
	}
	return fmt.Sprintf("claimUID %q is already bound to pod %q container %q on request %q", err.ClaimUID, err.PodUID, err.ContainerName, err.Request)
}

func (err ClaimAlreadyBoundError) Unwrap() error {
	return ErrClaimAlreadyBound
}

type ClaimCPUMismatchError struct {
	ClaimUID types.UID
	Expected cpuset.CPUSet
	Got      cpuset.CPUSet
}

func (err ClaimCPUMismatchError) Error() string {
	return fmt.Sprintf("validation failed for claim %q: cpuset mismatch (expected %q, got %q)", err.ClaimUID, err.Expected.String(), err.Got.String())
}

func (err ClaimCPUMismatchError) Unwrap() error {
	return ErrClaimCPUMismatch
}

type UnknownClaimError struct {
	ClaimUID types.UID
}

func (err UnknownClaimError) Error() string {
	return fmt.Sprintf("claim %q is not prepared by this driver", err.ClaimUID)
}

func (err UnknownClaimError) Unwrap() error {
	return ErrUnknownClaim
}

// ClaimRequest identifies a single request within a ResourceClaim.
// An empty Request targets all requests of the claim, used when upgrading from
// v0.3.x where running containers carry DRA_CPUSET_<uid> env var and not DRA_CPUSET_<uid>_<req>.
// TODO: consider enforcing canonical ClaimRequest construction via a constructor.
type ClaimRequest struct {
	ClaimUID types.UID
	Request  string
}

// IsWholeClaim reports whether cr targets the entire claim rather than a named request.
func (cr ClaimRequest) IsWholeClaim() bool {
	return cr.Request == wholeClaimRequestKey
}

type ClaimIdentifier struct {
	UID   types.UID
	Claim types.NamespacedName
}

func ClaimIdentifierFrom(claim *resourceapi.ResourceClaim) ClaimIdentifier {
	return ClaimIdentifier{
		UID: claim.UID,
		Claim: types.NamespacedName{
			Namespace: claim.Namespace,
			Name:      claim.Name,
		},
	}
}

func (ci ClaimIdentifier) Valid() bool {
	return ci.UID != ""
}

func (ci ClaimIdentifier) String() string {
	return fmt.Sprintf("<UID=%q %q>", ci.UID, ci.Claim.String())
}

// requestAllocation holds the CPUs allocated to one request in a claim and the
// container names within the claim's owning pod bound to that request.
type requestAllocation struct {
	cpus       cpuset.CPUSet
	containers sets.Set[string]
}

func (ra requestAllocation) clone() requestAllocation {
	var containers sets.Set[string]
	if ra.containers.Len() > 0 {
		containers = ra.containers.Clone()
	}
	return requestAllocation{
		cpus:       ra.cpus.Clone(),
		containers: containers,
	}
}

// claimAllocation holds a prepared ResourceClaim's CPUs, owning pod, and
// per-request allocations (keyed by request name, or "" for v0.3.x upgrades).
type claimAllocation struct {
	claim    types.NamespacedName
	ownerPod types.UID
	cpus     cpuset.CPUSet // union of all requests
	requests map[string]requestAllocation
}

func newClaimAllocation(claim ClaimIdentifier, requests map[string]cpuset.CPUSet) (claimAllocation, error) {
	if claim.UID == "" {
		return claimAllocation{}, errors.New("missing claim UID")
	}
	if len(requests) == 0 {
		return claimAllocation{}, fmt.Errorf("claim %q has no CPUs", claim)
	}
	allocation := claimAllocation{claim: claim.Claim}
	requestsSeq := func(yield func(string, requestAllocation) bool) {
		for name, cpus := range requests {
			if !yield(name, requestAllocation{cpus: cpus}) {
				return
			}
		}
	}
	if err := fillClaimAllocationFromRequests(&allocation, requestsSeq, len(requests)); err != nil {
		return claimAllocation{}, fmt.Errorf("claim %q: %w", claim, err)
	}
	return allocation, nil
}

func fillClaimAllocationFromRequests(ca *claimAllocation, requests iter.Seq2[string, requestAllocation], requestCount int) error {
	ca.cpus = cpuset.New()
	ca.requests = make(map[string]requestAllocation, requestCount)
	for name, req := range requests {
		if req.cpus.IsEmpty() {
			return fmt.Errorf("request %q has no CPUs", name)
		}
		if !ca.cpus.Intersection(req.cpus).IsEmpty() {
			return fmt.Errorf("request %q has CPUs %q that overlap another request", name, req.cpus.String())
		}
		ca.cpus = ca.cpus.Union(req.cpus)
		ca.requests[name] = req
	}
	if len(ca.requests) == 0 {
		return errors.New("allocation has no requests")
	}
	if _, hasLegacy := ca.requests[wholeClaimRequestKey]; hasLegacy && len(ca.requests) > 1 {
		return errors.New("cannot mix whole-claim and named requests")
	}
	return nil
}

// resolveRequests returns the sorted request names and CPUs matched by claimReq.
func (ca claimAllocation) resolveRequests(claimReq ClaimRequest) ([]string, cpuset.CPUSet, bool) {
	if claimReq.IsWholeClaim() {
		return slices.Sorted(maps.Keys(ca.requests)), ca.cpus, len(ca.requests) > 0
	}
	req, ok := ca.requests[claimReq.Request]
	if !ok {
		return nil, cpuset.New(), false
	}
	return []string{claimReq.Request}, req.cpus, true
}

// bind validates expectedCPUs and ownership for claimReq, then attaches
// containerName in podUID. Mutates ca in place and returns the mutated request names.
func (ca *claimAllocation) bind(claimReq ClaimRequest, podUID types.UID, containerName string, expectedCPUs cpuset.CPUSet, intraPodSharingAllowed bool) ([]string, error) {
	names, targetCPUs, ok := ca.resolveRequests(claimReq)
	if !ok {
		return nil, UnknownClaimError{ClaimUID: claimReq.ClaimUID}
	}
	if !targetCPUs.Equals(expectedCPUs) {
		return nil, ClaimCPUMismatchError{
			ClaimUID: claimReq.ClaimUID,
			Expected: targetCPUs,
			Got:      expectedCPUs,
		}
	}
	// A claim is owned by at most one pod; cross-pod sharing is not allowed
	// even across different requests of the same claim.
	if ca.ownerPod != "" && ca.ownerPod != podUID {
		return nil, ClaimAlreadyBoundError{ClaimUID: claimReq.ClaimUID, PodUID: ca.ownerPod}
	}
	if !intraPodSharingAllowed {
		for _, name := range names {
			if ca.requests[name].containers.Has(containerName) {
				// Allow already bound containers that are sharing to keep running and restarting if
				// publishNodeAllocatableResourceMapping is flipped from true to false.
				// Reason - when the pod was created, the scheduler and kubelet accounted for it and cgroup
				// enforcement is correct, so we can continue respecting it rather than rejecting it in the driver.
				continue
			}
			if holders := sets.List(ca.requests[name].containers); len(holders) > 0 {
				return nil, ClaimAlreadyBoundError{
					ClaimUID:      claimReq.ClaimUID,
					PodUID:        ca.ownerPod,
					ContainerName: holders[0],
					Request:       name,
				}
			}
		}
	}

	var changed []string
	for _, name := range names {
		req := ca.requests[name]
		if req.containers.Has(containerName) {
			continue
		}
		if req.containers == nil {
			req.containers = sets.New[string]()
		}
		req.containers.Insert(containerName)
		ca.requests[name] = req
		changed = append(changed, name)
	}
	if len(changed) > 0 {
		ca.ownerPod = podUID
	}
	return changed, nil
}

// unbind removes containerName from claimReq, clearing ownerPod if no bound
// containers remain. Mutates ca in place.
func (ca *claimAllocation) unbind(claimReq ClaimRequest, podUID types.UID, containerName string) bool {
	if ca.ownerPod != podUID {
		return false
	}
	names, _, ok := ca.resolveRequests(claimReq)
	if !ok {
		return false
	}
	removed := false
	for _, name := range names {
		req := ca.requests[name]
		if !req.containers.Has(containerName) {
			continue
		}
		req.containers.Delete(containerName)
		if req.containers.Len() == 0 {
			req.containers = nil
		}
		ca.requests[name] = req
		removed = true
	}
	if removed && !ca.hasBoundContainers() {
		ca.ownerPod = ""
	}
	return removed
}

func (ca claimAllocation) hasBoundContainers() bool {
	for _, req := range ca.requests {
		if req.containers.Len() > 0 {
			return true
		}
	}
	return false
}

func (ca claimAllocation) clone() claimAllocation {
	requests := make(map[string]requestAllocation, len(ca.requests))
	for name, req := range ca.requests {
		requests[name] = req.clone()
	}
	return claimAllocation{
		claim:    ca.claim,
		ownerPod: ca.ownerPod,
		cpus:     ca.cpus.Clone(),
		requests: requests,
	}
}

// AllocationState is the single source of truth for CPU allocations on a node.
// It tracks two lifecycles:
//   - DRA (claim-level): Reserve and Release add and remove prepared claim CPUs.
//   - NRI (container-level): Bind, Unbind, and IsOwner attach containers within
//     a claim's owning pod to individual requests of that claim.
type AllocationState struct {
	mu                       sync.RWMutex
	nodeName                 string
	availableCPUs            cpuset.CPUSet
	reservedCPUs             cpuset.CPUSet
	preparedCPUs             cpuset.CPUSet
	sharedOnlyCPUs           cpuset.CPUSet
	resourceClaimAllocations map[types.UID]claimAllocation
	topologyFingerprint      string
	intraPodSharingAllowed   bool
}

// AllocationStateConfig configures an AllocationState.
type AllocationStateConfig struct {
	NodeName     string
	ReservedCPUs cpuset.CPUSet
	// SharedOnlyCPUs are never claimed and always belong to the shared pool.
	SharedOnlyCPUs         cpuset.CPUSet
	IntraPodSharingAllowed bool
}

// AllocationSnapshot is a point-in-time summary of CPU allocation state.
type AllocationSnapshot struct {
	AllocatedCPUs        int
	AvailableCPUs        int
	ReservedCPUs         int
	ActiveResourceClaims int
}

// NewAllocationState creates a new AllocationState bound to a node.
func NewAllocationState(cpuTopology *cpuinfo.CPUTopology, config AllocationStateConfig) *AllocationState {
	cpuIDs := []int{}
	for cpuID := range cpuTopology.CPUDetails {
		cpuIDs = append(cpuIDs, cpuID)
	}
	allCPUsSet := cpuset.New(cpuIDs...)
	reservedCPUs := config.ReservedCPUs.Clone()
	sharedOnlyCPUs := config.SharedOnlyCPUs.Clone()
	availableCPUs := allCPUsSet.Difference(reservedCPUs).Difference(sharedOnlyCPUs)

	return &AllocationState{
		nodeName:                 config.NodeName,
		availableCPUs:            availableCPUs,
		reservedCPUs:             reservedCPUs,
		preparedCPUs:             cpuset.New(),
		sharedOnlyCPUs:           sharedOnlyCPUs,
		resourceClaimAllocations: make(map[types.UID]claimAllocation),
		topologyFingerprint:      MakeTopologyFingerprint(*cpuTopology),
		intraPodSharingAllowed:   config.IntraPodSharingAllowed,
	}
}

// Reserve records a prepared claim. Its CPUs remain unavailable
// to shared containers and other exclusive claims until Unprepare. When shared
// containers are present, the reservation must leave at least one CPU in the
// shared pool because NRI cannot represent an empty CPUSet.
func (s *AllocationState) Reserve(logger logr.Logger, checkpointMgr checkpoint.Manager, claim ClaimIdentifier, requests map[string]cpuset.CPUSet, hasSharedContainers bool) error {
	newAllocation, err := newClaimAllocation(claim, requests)
	if err != nil {
		return err
	}
	cpus := newAllocation.cpus // shortcut
	s.mu.Lock()
	defer s.mu.Unlock()
	if !claim.Valid() {
		return fmt.Errorf("invalid claim identifier %+v", claim)
	}
	if cpus.IsEmpty() {
		return fmt.Errorf("claim %q has no CPUs", claim.UID)
	}
	if allocation, ok := s.resourceClaimAllocations[claim.UID]; ok {
		if !allocation.cpus.Equals(cpus) {
			return fmt.Errorf("claim %q is already prepared with CPUs %q (requested %q)", claim.UID, allocation.cpus.String(), cpus.String())
		}
		// Equal union CPUs can still have different per-request splits.
		if !maps.EqualFunc(allocation.requests, requests, func(existing requestAllocation, want cpuset.CPUSet) bool {
			return existing.cpus.Equals(want)
		}) {
			return fmt.Errorf("claim %q is already prepared with different per-request CPU allocations", claim.UID)
		}
		return nil
	}
	if !cpus.IsSubsetOf(s.availableLocked()) {
		return fmt.Errorf("claim %q has overlapping CPU assignment %q", claim.UID, cpus.String())
	}
	if hasSharedContainers && s.sharedLocked().Difference(cpus).IsEmpty() {
		return fmt.Errorf("claim %q would exhaust the shared CPU pool while shared containers are running", claim.UID)
	}
	candidate := s.cloneLocked()
	candidate.resourceClaimAllocations[claim.UID] = newAllocation
	candidate.preparedCPUs = candidate.preparedCPUs.Union(cpus)
	if err := s.commitLocked(logger, checkpointMgr, candidate); err != nil {
		return err
	}
	logger.Info("reserved allocation for resource claim", "cpus", cpus.String())
	return nil
}

// Release removes a prepared claim, releasing its CPUs and ownership.
func (s *AllocationState) Release(logger logr.Logger, checkpointMgr checkpoint.Manager, claimUID types.UID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	allocation, ok := s.resourceClaimAllocations[claimUID]
	if !ok {
		return nil
	}
	candidate := s.cloneLocked()
	candidate.removeLocked(claimUID)
	if err := s.commitLocked(logger, checkpointMgr, candidate); err != nil {
		return err
	}
	logger.Info("removed allocation for resource claim", "cpus", allocation.cpus.String())
	return nil
}

// Bind validates prepared allocations and atomically binds containerName in
// podUID to every entry in expected. Each claim can be owned by at most one
// pod. When intra-pod sharing is disabled, a container cannot newly bind a
// request that another container of the pod already holds.
// It returns only newly bound entries so callers can roll back on failure.
// TODO: split CPU validation from ownership binding in a follow-up cleanup.
func (s *AllocationState) Bind(logger logr.Logger, checkpointMgr checkpoint.Manager, podUID types.UID, containerName string, expected map[ClaimRequest]cpuset.CPUSet) ([]ClaimRequest, error) {
	if len(expected) == 0 {
		return nil, ErrEmptyClaimList
	}
	if podUID == "" || containerName == "" {
		return nil, fmt.Errorf("invalid container identity podUID=%q containerName=%q: provide both a pod UID and container name", podUID, containerName)
	}
	logger = logger.WithValues("podUID", podUID, "containerName", containerName)

	s.mu.Lock()
	defer s.mu.Unlock()

	candidate := s.cloneLocked()
	var updated []ClaimRequest
	for claimReq, cpus := range expected {
		allocation, ok := candidate.resourceClaimAllocations[claimReq.ClaimUID]
		if !ok {
			return nil, UnknownClaimError{ClaimUID: claimReq.ClaimUID}
		}
		changedRequests, err := allocation.bind(claimReq, podUID, containerName, cpus, s.intraPodSharingAllowed)
		if err != nil {
			return nil, err
		}
		if len(changedRequests) == 0 {
			logger.V(2).Info("claim bound again to the same container", "claimUID", claimReq.ClaimUID, "request", claimReq.Request)
			continue
		}
		candidate.resourceClaimAllocations[claimReq.ClaimUID] = allocation
		for _, name := range changedRequests {
			updated = append(updated, ClaimRequest{ClaimUID: claimReq.ClaimUID, Request: name})
		}
	}
	if len(updated) == 0 {
		return nil, nil
	}
	if err := s.commitLocked(logger, checkpointMgr, candidate); err != nil {
		return nil, err
	}
	for _, claimReq := range updated {
		logger.V(4).Info("claim bound", "claimUID", claimReq.ClaimUID, "request", claimReq.Request)
	}
	return updated, nil
}

// Unbind detaches containerName in podUID from the given claim requests without
// releasing the prepared claims. If no bound containers remain on a claim, its
// owning pod is cleared.
func (s *AllocationState) Unbind(logger logr.Logger, checkpointMgr checkpoint.Manager, podUID types.UID, containerName string, requests ...ClaimRequest) error {
	if len(requests) == 0 {
		return nil
	}
	if podUID == "" || containerName == "" {
		return fmt.Errorf("invalid container identity podUID=%q containerName=%q: provide both a pod UID and container name", podUID, containerName)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	candidate := s.cloneLocked()
	changed := 0
	for _, claimReq := range requests {
		allocation, ok := candidate.resourceClaimAllocations[claimReq.ClaimUID]
		if !ok {
			logger.V(2).Info("claim was not reserved, ignored", "claimUID", claimReq.ClaimUID)
			continue
		}
		if !allocation.unbind(claimReq, podUID, containerName) {
			continue
		}
		candidate.resourceClaimAllocations[claimReq.ClaimUID] = allocation
		logger.V(4).Info("unbinding claim", "claimUID", claimReq.ClaimUID, "request", claimReq.Request, "podUID", podUID, "containerName", containerName)
		changed++
	}
	if changed == 0 {
		return nil
	}
	if err := s.commitLocked(logger, checkpointMgr, candidate); err != nil {
		return err
	}
	logger.V(4).Info("claim unbind completed", "requests", requests, "unbound", changed, "requested", len(requests))
	return nil
}

// IsOwner reports whether containerName in podUID is bound to req.
// When req.IsWholeClaim() is true, containerName must be bound to every request
// of the claim.
func (s *AllocationState) IsOwner(podUID types.UID, containerName string, req ClaimRequest) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	info, found := s.resourceClaimAllocations[req.ClaimUID]
	if !found || info.ownerPod == "" || info.ownerPod != podUID {
		return false
	}
	names, _, ok := info.resolveRequests(req)
	if !ok {
		return false
	}
	for _, name := range names {
		if !info.requests[name].containers.Has(containerName) {
			return false
		}
	}
	return true
}

// GetAvailableCPUs returns the CPUs exclusive claims can still be prepared on.
func (s *AllocationState) GetAvailableCPUs() cpuset.CPUSet {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.availableLocked()
}

// GetSharedCPUs returns CPUs available to shared containers.
func (s *AllocationState) GetSharedCPUs() cpuset.CPUSet {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sharedLocked()
}

func (s *AllocationState) availableLocked() cpuset.CPUSet {
	return s.availableCPUs.Difference(s.preparedCPUs)
}

func (s *AllocationState) sharedLocked() cpuset.CPUSet {
	return s.availableLocked().Union(s.sharedOnlyCPUs)
}

// GetResourceClaimAllocation returns the cpuset for a given resource claim.
func (s *AllocationState) GetResourceClaimAllocation(claimUID types.UID) (cpuset.CPUSet, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	allocation, ok := s.resourceClaimAllocations[claimUID]
	return allocation.cpus, ok
}

// GetResourceClaimRequests returns a copy of the per-request CPU allocations for a claim.
func (s *AllocationState) GetResourceClaimRequests(claimUID types.UID) (map[string]cpuset.CPUSet, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	allocation, ok := s.resourceClaimAllocations[claimUID]
	if !ok {
		return nil, false
	}
	requests := make(map[string]cpuset.CPUSet, len(allocation.requests))
	for name, req := range allocation.requests {
		requests[name] = req.cpus.Clone()
	}
	return requests, true
}

// GetReservedCPUs returns the set of reserved CPUs.
func (s *AllocationState) GetReservedCPUs() cpuset.CPUSet {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.reservedCPUs
}

// GetPreparedCPUs returns the CPUs reserved for prepared claims.
func (s *AllocationState) GetPreparedCPUs() cpuset.CPUSet {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.preparedCPUs
}

// Snapshot returns a point-in-time summary of CPU allocation state.
func (s *AllocationState) Snapshot() AllocationSnapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return AllocationSnapshot{
		AllocatedCPUs:        s.preparedCPUs.Size(),
		AvailableCPUs:        s.availableLocked().Size(),
		ReservedCPUs:         s.reservedCPUs.Size(),
		ActiveResourceClaims: len(s.resourceClaimAllocations),
	}
}

// Clone copies allocation state without sharing maps or locks.
func (s *AllocationState) Clone() *AllocationState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cloneLocked()
}

func (s *AllocationState) cloneEmptyLocked() *AllocationState {
	return &AllocationState{
		nodeName:                 s.nodeName,
		availableCPUs:            s.availableCPUs.Clone(),
		reservedCPUs:             s.reservedCPUs.Clone(),
		preparedCPUs:             cpuset.New(),
		sharedOnlyCPUs:           s.sharedOnlyCPUs.Clone(),
		resourceClaimAllocations: make(map[types.UID]claimAllocation),
		topologyFingerprint:      s.topologyFingerprint,
		intraPodSharingAllowed:   s.intraPodSharingAllowed,
	}
}

func (s *AllocationState) cloneLocked() *AllocationState {
	allocations := make(map[types.UID]claimAllocation, len(s.resourceClaimAllocations))
	for uid, info := range s.resourceClaimAllocations {
		allocations[uid] = info.clone()
	}

	return &AllocationState{
		nodeName:                 s.nodeName,
		availableCPUs:            s.availableCPUs.Clone(),
		reservedCPUs:             s.reservedCPUs.Clone(),
		preparedCPUs:             s.preparedCPUs.Clone(),
		sharedOnlyCPUs:           s.sharedOnlyCPUs.Clone(),
		resourceClaimAllocations: allocations,
		topologyFingerprint:      s.topologyFingerprint,
		intraPodSharingAllowed:   s.intraPodSharingAllowed,
	}
}

func (s *AllocationState) commitLocked(logger logr.Logger, checkpointMgr checkpoint.Manager, candidate *AllocationState) error {
	if checkpointMgr == nil {
		return ErrNilCheckpointManager
	}
	if err := candidate.storeStateLocked(logger, checkpointMgr); err != nil {
		return err
	}
	s.applyLocked(candidate)
	return nil
}

func (s *AllocationState) applyLocked(candidate *AllocationState) {
	s.resourceClaimAllocations = candidate.resourceClaimAllocations
	s.preparedCPUs = candidate.preparedCPUs
}

func (s *AllocationState) removeLocked(claimUID types.UID) {
	allocation, ok := s.resourceClaimAllocations[claimUID]
	if !ok {
		return
	}
	delete(s.resourceClaimAllocations, claimUID)
	s.preparedCPUs = s.preparedCPUs.Difference(allocation.cpus)
}
