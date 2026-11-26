/*
Copyright Confidential Containers Contributors.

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

package controllers

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

// isNamespaceEligible reports whether the operator may manage the given
// namespace under the configured watch mode. In multi-namespace mode the
// namespace must currently carry TrusteeNamespaceLabel=true. This is checked
// against live cluster state on every reconcile because events from owned
// dependents are not filtered by the watch predicate, and because a namespace
// can be opted out after resources were already created.
//
// In single-namespace mode, the configured WatchNamespace is eligible. An
// empty WatchNamespace applies no restriction (useful for tests constructing
// reconcilers directly).
func isNamespaceEligible(ctx context.Context, c client.Client, watchMode, watchNamespace, namespace string) (bool, error) {
	if watchMode != WatchModeMultiNamespace {
		return watchNamespace == "" || namespace == watchNamespace, nil
	}

	ns := &corev1.Namespace{}
	if err := c.Get(ctx, types.NamespacedName{Name: namespace}, ns); err != nil {
		if k8serrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}

	return namespaceLabelEnabled(ns), nil
}

// namespaceLabelEnabled reports whether a namespace is labelled to opt in to
// trustee management.
func namespaceLabelEnabled(ns *corev1.Namespace) bool {
	return ns != nil && ns.Labels[TrusteeNamespaceLabel] == "true"
}

// objectBeingDeleted reports whether an object has a deletion timestamp. Such
// objects must still be reconciled so finalizer cleanup can finish even after
// their namespace is no longer opted in.
func objectBeingDeleted(obj metav1.Object) bool {
	return obj != nil && obj.GetDeletionTimestamp() != nil
}

// namespaceOptInPredicate fires only when a namespace becomes opted in, either
// because it was created with TrusteeNamespaceLabel=true or because the label
// was added/changed to true. Existing resources in the namespace are then
// enqueued by the namespace mapper.
func namespaceOptInPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			ns, ok := e.Object.(*corev1.Namespace)
			return ok && namespaceLabelEnabled(ns)
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldNS, ok := e.ObjectOld.(*corev1.Namespace)
			if !ok {
				return false
			}
			newNS, ok := e.ObjectNew.(*corev1.Namespace)
			if !ok {
				return false
			}
			return !namespaceLabelEnabled(oldNS) && namespaceLabelEnabled(newNS)
		},
		DeleteFunc:  func(e event.DeleteEvent) bool { return false },
		GenericFunc: func(e event.GenericEvent) bool { return false },
	}
}
