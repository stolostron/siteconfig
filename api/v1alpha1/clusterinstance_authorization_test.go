/*
Copyright 2025.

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

package v1alpha1

import (
	"context"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

func TestClusterInstanceAuthorization(t *testing.T) {
	instance := &ClusterInstance{
		ObjectMeta: metav1.ObjectMeta{Namespace: "clusters", Name: "site"},
		Spec:       ClusterInstanceSpec{Nodes: []NodeSpec{{HostRef: &HostRef{Namespace: "inventory", Name: "host"}}}},
	}
	requester := "system:serviceaccount:gitops:controller"
	for _, denied := range []string{"", provisioningResource, allocationResource} {
		t.Run("denied="+denied, func(t *testing.T) {
			var resources []string
			reviewer := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
				Create: func(_ context.Context, _ client.WithWatch, object client.Object, _ ...client.CreateOption) error {
					review := object.(*authorizationv1.SubjectAccessReview)
					target := review.Spec.ResourceAttributes
					resources = append(resources, target.Resource)
					if review.Spec.User != requester || target.Group != GroupVersion.Group {
						t.Fatalf("unexpected authorization subject or group: %+v", review.Spec)
					}
					switch target.Resource {
					case provisioningResource:
						if target.Namespace != "clusters" || target.Name != "site" || target.Verb != "provision" {
							t.Fatalf("unexpected provisioning target: %+v", target)
						}
					case allocationResource:
						if target.Namespace != "inventory" || target.Name != "host" || target.Verb != "allocate" {
							t.Fatalf("unexpected allocation target: %+v", target)
						}
					default:
						t.Fatalf("unexpected resource: %s", target.Resource)
					}
					review.Status.Allowed = target.Resource != denied
					return nil
				},
			}).Build()
			validator := &authorizedClusterInstanceValidator{client: reviewer}
			ctx := admission.NewContextWithRequest(context.Background(), admission.Request{
				AdmissionRequest: admissionv1.AdmissionRequest{UserInfo: authenticationv1.UserInfo{Username: requester}},
			})
			if _, err := validator.ValidateDelete(ctx, instance); (err != nil) != (denied != "") {
				t.Fatalf("unexpected authorization result: %v", err)
			}
			wantChecks := 2
			if denied == provisioningResource {
				wantChecks = 1
			}
			if len(resources) != wantChecks {
				t.Fatalf("authorization checked %v, expected %d checks", resources, wantChecks)
			}
		})
	}
}
