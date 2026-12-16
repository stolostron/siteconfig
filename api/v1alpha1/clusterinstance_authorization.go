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
	"fmt"

	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// These authorization-only resources are separate from the OLM-owned API.
const (
	provisioningResource = "clusterinstanceprovisioning"
	allocationResource   = "baremetalhostallocations"
)

type authorizedClusterInstanceValidator struct {
	clusterInstanceValidator
	client client.Client
}

func (v *authorizedClusterInstanceValidator) ValidateCreate(ctx context.Context, instance *ClusterInstance) (admission.Warnings, error) {
	if err := v.authorize(ctx, instance); err != nil {
		return nil, err
	}
	return v.clusterInstanceValidator.ValidateCreate(ctx, instance)
}

func (v *authorizedClusterInstanceValidator) ValidateUpdate(ctx context.Context, oldInstance, newInstance *ClusterInstance) (admission.Warnings, error) {
	if err := v.authorize(ctx, newInstance, oldInstance); err != nil {
		return nil, err
	}
	return v.clusterInstanceValidator.ValidateUpdate(ctx, oldInstance, newInstance)
}

func (v *authorizedClusterInstanceValidator) ValidateDelete(ctx context.Context, instance *ClusterInstance) (admission.Warnings, error) {
	return nil, v.authorize(ctx, instance)
}

func (v *authorizedClusterInstanceValidator) authorize(ctx context.Context, instance *ClusterInstance, previous ...*ClusterInstance) error {
	req, err := admission.RequestFromContext(ctx)
	if err != nil || req.UserInfo.Username == "" {
		return fmt.Errorf("missing ClusterInstance admission requester")
	}

	extra := make(map[string]authorizationv1.ExtraValue, len(req.UserInfo.Extra))
	for key, values := range req.UserInfo.Extra {
		extra[key] = authorizationv1.ExtraValue(values)
	}
	check := func(resource, verb, namespace, name string) error {
		attributes := &authorizationv1.ResourceAttributes{
			Group: GroupVersion.Group, Resource: resource, Verb: verb, Namespace: namespace, Name: name,
		}
		review := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
			User: req.UserInfo.Username, UID: req.UserInfo.UID, Groups: req.UserInfo.Groups, Extra: extra,
			ResourceAttributes: attributes,
		}}
		if err := v.client.Create(ctx, review); err != nil {
			return fmt.Errorf("reviewing ClusterInstance authorization: %w", err)
		}
		if review.Status.EvaluationError != "" {
			return fmt.Errorf("ClusterInstance authorization evaluation failed")
		}
		if !review.Status.Allowed || review.Status.Denied {
			return apierrors.NewForbidden(GroupVersion.WithResource(resource).GroupResource(), name,
				fmt.Errorf("%s permission required in namespace %q", verb, namespace))
		}
		return nil
	}

	if err := check(provisioningResource, "provision", instance.Namespace, instance.Name); err != nil {
		return err
	}
	checked := make(map[HostRef]struct{})
	for _, candidate := range append(previous, instance) {
		for _, node := range candidate.Spec.Nodes {
			if node.HostRef == nil {
				continue
			}
			host := *node.HostRef
			if host.Name == "" || host.Namespace == "" {
				return fmt.Errorf("hostRef requires a name and namespace")
			}
			if _, ok := checked[host]; ok {
				continue
			}
			if err := check(allocationResource, "allocate", host.Namespace, host.Name); err != nil {
				return err
			}
			checked[host] = struct{}{}
		}
	}
	return nil
}
