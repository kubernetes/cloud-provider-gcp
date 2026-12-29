/*
Copyright 2025 The Kubernetes Authors.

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
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
)

var gkeCCMClasses = sets.NewString(
	"networking.gke.io/l4-regional-external-legacy",
	"networking.gke.io/l4-regional-internal-legacy",
)

// shouldEnqueueOnUpdate limits cleanup to managed Services: the default controller sets
// the same finalizer. needsUpdate covers the type change that clears the class.
func shouldEnqueueOnUpdate(oldSvc, curSvc *v1.Service) bool {
	return needsUpdate(oldSvc, curSvc) || (needsCleanup(curSvc) && WantsLoadBalancer(curSvc))
}

// isUnmanagedLoadBalancer reports a LoadBalancer Service owned by another controller.
// Non-LoadBalancer Services fall through so cleanup still runs after the class is cleared.
func isUnmanagedLoadBalancer(svc *v1.Service) bool {
	return svc.Spec.Type == v1.ServiceTypeLoadBalancer && !WantsLoadBalancer(svc)
}
