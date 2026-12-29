/*
Copyright 2026 The Kubernetes Authors.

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

package service

import (
	"context"
	"errors"
	"testing"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	servicehelper "k8s.io/cloud-provider/service/helpers"
)

const testLegacyExternalClass = "networking.gke.io/l4-regional-external-legacy"

// fakeBalancer records which services each cloudprovider.LoadBalancer call was made for.
type fakeBalancer struct {
	exists      bool
	failDeletes int // number of EnsureLoadBalancerDeleted calls to fail first
	ensured     []types.UID
	deleted     []types.UID
}

func (f *fakeBalancer) GetLoadBalancer(_ context.Context, _ string, _ *v1.Service) (*v1.LoadBalancerStatus, bool, error) {
	return &v1.LoadBalancerStatus{}, f.exists, nil
}

func (f *fakeBalancer) GetLoadBalancerName(_ context.Context, _ string, svc *v1.Service) string {
	return "a" + string(svc.UID)
}

func (f *fakeBalancer) EnsureLoadBalancer(_ context.Context, _ string, svc *v1.Service, _ []*v1.Node) (*v1.LoadBalancerStatus, error) {
	f.ensured = append(f.ensured, svc.UID)
	return &v1.LoadBalancerStatus{Ingress: []v1.LoadBalancerIngress{{IP: "203.0.113.10"}}}, nil
}

func (f *fakeBalancer) UpdateLoadBalancer(_ context.Context, _ string, _ *v1.Service, _ []*v1.Node) error {
	return nil
}

func (f *fakeBalancer) EnsureLoadBalancerDeleted(_ context.Context, _ string, svc *v1.Service) error {
	f.deleted = append(f.deleted, svc.UID)
	if f.failDeletes > 0 {
		f.failDeletes--
		return errors.New("resource not ready")
	}
	return nil
}

func newTestService(uid types.UID, svcType v1.ServiceType, class *string, deleting bool) *v1.Service {
	svc := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "svc",
			Namespace:  "default",
			UID:        uid,
			Finalizers: []string{servicehelper.LoadBalancerCleanupFinalizer},
		},
		Spec: v1.ServiceSpec{Type: svcType, LoadBalancerClass: class},
	}
	if deleting {
		now := metav1.Now()
		svc.DeletionTimestamp = &now
	}
	return svc
}

func newTestController(balancer *fakeBalancer, objects ...*v1.Service) (*Controller, *fake.Clientset) {
	client := fake.NewSimpleClientset()
	for _, svc := range objects {
		client.Tracker().Add(svc)
	}
	c := &Controller{
		kubeClient:      client,
		balancer:        balancer,
		cache:           &serviceCache{serviceMap: make(map[string]*cachedService)},
		eventRecorder:   record.NewFakeRecorder(100),
		nodeLister:      corelisters.NewNodeLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})),
		lastSyncedNodes: make(map[string][]*v1.Node),
	}
	return c, client
}

func patchCount(client *fake.Clientset) int {
	n := 0
	for _, a := range client.Actions() {
		if a.GetVerb() == "patch" {
			n++
		}
	}
	return n
}

// TestClasslessServiceRecreatedWithSameName covers a classless Service deleted and
// recreated under the same name: both copies belong to the default controller.
func TestClasslessServiceRecreatedWithSameName(t *testing.T) {
	const key = "default/svc"
	oldSvc := newTestService("old-uid", v1.ServiceTypeLoadBalancer, nil, true)
	newSvc := newTestService("new-uid", v1.ServiceTypeLoadBalancer, nil, false)
	balancer := &fakeBalancer{exists: true}
	c, client := newTestController(balancer, newSvc)

	if err := c.processServiceCreateOrUpdate(context.Background(), oldSvc, key); err != nil {
		t.Fatalf("sync of deleting service: %v", err)
	}
	if err := c.processServiceCreateOrUpdate(context.Background(), newSvc, key); err != nil {
		t.Fatalf("sync of recreated service: %v", err)
	}

	if len(balancer.deleted) != 0 || len(balancer.ensured) != 0 {
		t.Errorf("load balancer calls: deleted=%v ensured=%v, want none", balancer.deleted, balancer.ensured)
	}
	if n := patchCount(client); n != 0 {
		t.Errorf("got %d patches to the service, want 0", n)
	}
	if _, ok := c.cache.get(key); ok {
		t.Errorf("unmanaged service %s was left in the cache", key)
	}
}

func TestManagedServiceIsSynced(t *testing.T) {
	const key = "default/svc"
	class := testLegacyExternalClass
	svc := newTestService("uid", v1.ServiceTypeLoadBalancer, &class, false)
	balancer := &fakeBalancer{}
	c, _ := newTestController(balancer, svc)

	if err := c.processServiceCreateOrUpdate(context.Background(), svc, key); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if len(balancer.ensured) != 1 {
		t.Errorf("EnsureLoadBalancer calls = %v, want one", balancer.ensured)
	}
}

// TestManagedServiceTypeChangeIsCleanedUp checks that cleanup still runs after
// the API server clears loadBalancerClass on a change away from LoadBalancer.
func TestManagedServiceTypeChangeIsCleanedUp(t *testing.T) {
	const key = "default/svc"
	class := testLegacyExternalClass
	lbSvc := newTestService("uid", v1.ServiceTypeLoadBalancer, &class, false)
	clusterIPSvc := newTestService("uid", v1.ServiceTypeClusterIP, nil, false)
	balancer := &fakeBalancer{exists: true}
	c, _ := newTestController(balancer, clusterIPSvc)

	if err := c.processServiceCreateOrUpdate(context.Background(), lbSvc, key); err != nil {
		t.Fatalf("sync of LoadBalancer service: %v", err)
	}
	if err := c.processServiceCreateOrUpdate(context.Background(), clusterIPSvc, key); err != nil {
		t.Fatalf("sync after type change: %v", err)
	}
	if len(balancer.deleted) != 1 || balancer.deleted[0] != "uid" {
		t.Errorf("EnsureLoadBalancerDeleted calls = %v, want [uid]", balancer.deleted)
	}
}

// TestManagedServiceReplacedByClasslessService checks that the old managed load
// balancer is removed while the classless replacement is left alone.
func TestManagedServiceReplacedByClasslessService(t *testing.T) {
	const key = "default/svc"
	class := testLegacyExternalClass
	oldSvc := newTestService("old-uid", v1.ServiceTypeLoadBalancer, &class, false)
	newSvc := newTestService("new-uid", v1.ServiceTypeLoadBalancer, nil, false)
	balancer := &fakeBalancer{exists: true}
	c, client := newTestController(balancer, newSvc)

	if err := c.processServiceCreateOrUpdate(context.Background(), oldSvc, key); err != nil {
		t.Fatalf("sync of managed service: %v", err)
	}
	patchesBefore := patchCount(client)
	if err := c.processServiceCreateOrUpdate(context.Background(), newSvc, key); err != nil {
		t.Fatalf("sync of replacement: %v", err)
	}
	if len(balancer.deleted) != 1 || balancer.deleted[0] != "old-uid" {
		t.Errorf("EnsureLoadBalancerDeleted calls = %v, want [old-uid]", balancer.deleted)
	}
	if n := patchCount(client) - patchesBefore; n != 0 {
		t.Errorf("got %d patches to the replacement service, want 0", n)
	}
}

func TestEnqueueFilters(t *testing.T) {
	class := testLegacyExternalClass
	otherClass := "example.com/other"
	classlessLB := newTestService("uid", v1.ServiceTypeLoadBalancer, nil, false)
	classlessLBDeleting := newTestService("uid", v1.ServiceTypeLoadBalancer, nil, true)
	classlessClusterIP := newTestService("uid", v1.ServiceTypeClusterIP, nil, false)
	otherClassDeleting := newTestService("uid", v1.ServiceTypeLoadBalancer, &otherClass, true)
	managedLB := newTestService("uid", v1.ServiceTypeLoadBalancer, &class, false)
	managedLBDeleting := newTestService("uid", v1.ServiceTypeLoadBalancer, &class, true)
	// The API server clears loadBalancerClass when the type changes away from LoadBalancer.
	managedNowClusterIP := newTestService("uid", v1.ServiceTypeClusterIP, nil, false)

	addCases := []struct {
		name string
		svc  *v1.Service
		want bool
	}{
		{"classless LoadBalancer", classlessLB, false},
		{"classless LoadBalancer being deleted", classlessLBDeleting, false},
		{"classless ClusterIP with cleanup finalizer", classlessClusterIP, false},
		{"other class being deleted", otherClassDeleting, false},
		{"managed LoadBalancer", managedLB, true},
		{"managed LoadBalancer being deleted", managedLBDeleting, true},
	}
	for _, tc := range addCases {
		t.Run("add/"+tc.name, func(t *testing.T) {
			if got := WantsLoadBalancer(tc.svc); got != tc.want {
				t.Errorf("WantsLoadBalancer() = %v, want %v", got, tc.want)
			}
		})
	}

	updateCases := []struct {
		name     string
		old, cur *v1.Service
		want     bool
	}{
		{"classless LoadBalancer starts deleting", classlessLB, classlessLBDeleting, false},
		{"classless LoadBalancer changed to ClusterIP", classlessLB, classlessClusterIP, false},
		{"managed LoadBalancer starts deleting", managedLB, managedLBDeleting, true},
		{"managed LoadBalancer changed to ClusterIP", managedLB, managedNowClusterIP, true},
	}
	for _, tc := range updateCases {
		t.Run("update/"+tc.name, func(t *testing.T) {
			if got := shouldEnqueueOnUpdate(tc.old, tc.cur); got != tc.want {
				t.Errorf("shouldEnqueueOnUpdate() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestManagedServiceTypeChangeRetriesFailedDelete checks that the queue retry, not
// a new informer event, finishes cleanup once the class has been cleared.
func TestManagedServiceTypeChangeRetriesFailedDelete(t *testing.T) {
	const key = "default/svc"
	class := testLegacyExternalClass
	lbSvc := newTestService("uid", v1.ServiceTypeLoadBalancer, &class, false)
	clusterIPSvc := newTestService("uid", v1.ServiceTypeClusterIP, nil, false)
	balancer := &fakeBalancer{exists: true, failDeletes: 1}
	c, _ := newTestController(balancer, clusterIPSvc)

	if err := c.processServiceCreateOrUpdate(context.Background(), lbSvc, key); err != nil {
		t.Fatalf("sync of LoadBalancer service: %v", err)
	}
	if err := c.processServiceCreateOrUpdate(context.Background(), clusterIPSvc, key); err == nil {
		t.Fatalf("first cleanup attempt succeeded, want the injected error")
	}
	if err := c.processServiceCreateOrUpdate(context.Background(), clusterIPSvc, key); err != nil {
		t.Fatalf("retried cleanup: %v", err)
	}
	if len(balancer.deleted) != 2 {
		t.Errorf("EnsureLoadBalancerDeleted calls = %v, want two", balancer.deleted)
	}
	if _, ok := c.cache.get(key); ok {
		t.Errorf("service %s was left in the cache after cleanup", key)
	}
}

// TestManagedServiceBecomesClasslessLoadBalancer: managed → ClusterIP (cleanup fails) →
// classless LoadBalancer, same UID; the retry must leave the default controller's LB.
func TestManagedServiceBecomesClasslessLoadBalancer(t *testing.T) {
	const key = "default/svc"
	class := testLegacyExternalClass
	lbSvc := newTestService("uid", v1.ServiceTypeLoadBalancer, &class, false)
	clusterIPSvc := newTestService("uid", v1.ServiceTypeClusterIP, nil, false)
	classlessLB := newTestService("uid", v1.ServiceTypeLoadBalancer, nil, false)
	balancer := &fakeBalancer{exists: true, failDeletes: 1}
	c, client := newTestController(balancer, classlessLB)

	if err := c.processServiceCreateOrUpdate(context.Background(), lbSvc, key); err != nil {
		t.Fatalf("sync of LoadBalancer service: %v", err)
	}
	if err := c.processServiceCreateOrUpdate(context.Background(), clusterIPSvc, key); err == nil {
		t.Fatalf("cleanup succeeded, want the injected error")
	}
	deletesBefore, patchesBefore := len(balancer.deleted), patchCount(client)
	if err := c.processServiceCreateOrUpdate(context.Background(), classlessLB, key); err != nil {
		t.Fatalf("retry on classless LoadBalancer: %v", err)
	}
	if n := len(balancer.deleted) - deletesBefore; n != 0 {
		t.Errorf("got %d EnsureLoadBalancerDeleted calls on the retry, want 0", n)
	}
	if n := patchCount(client) - patchesBefore; n != 0 {
		t.Errorf("got %d patches on the retry, want 0", n)
	}
	if _, ok := c.cache.get(key); ok {
		t.Errorf("unmanaged service %s was left in the cache", key)
	}
}
