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
	"testing"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	confidentialcontainersorgv1alpha1 "github.com/confidential-containers/trustee-operator/api/v1alpha1"
)

func namespaceFilterTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		corev1.AddToScheme,
		appsv1.AddToScheme,
		confidentialcontainersorgv1alpha1.AddToScheme,
	} {
		if err := add(scheme); err != nil {
			t.Fatalf("failed to add scheme: %v", err)
		}
	}
	return scheme
}

func TestIsNamespaceEligible(t *testing.T) {
	scheme := namespaceFilterTestScheme(t)
	enabledNS := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "enabled",
			Labels: map[string]string{TrusteeNamespaceLabel: "true"},
		},
	}
	disabledNS := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: "disabled"},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(enabledNS, disabledNS).Build()

	cases := []struct {
		name           string
		watchMode      string
		watchNamespace string
		namespace      string
		want           bool
	}{
		{name: "multi enabled", watchMode: WatchModeMultiNamespace, namespace: "enabled", want: true},
		{name: "multi disabled", watchMode: WatchModeMultiNamespace, namespace: "disabled", want: false},
		{name: "single matching", watchMode: WatchModeSingleNamespace, watchNamespace: "disabled", namespace: "disabled", want: true},
		{name: "single mismatching", watchMode: WatchModeSingleNamespace, watchNamespace: "enabled", namespace: "disabled", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := isNamespaceEligible(context.Background(), c, tc.watchMode, tc.watchNamespace, tc.namespace)
			if err != nil {
				t.Fatalf("isNamespaceEligible returned error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("isNamespaceEligible() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestNamespaceOptInPredicate(t *testing.T) {
	p := namespaceOptInPredicate()
	enabled := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns", Labels: map[string]string{TrusteeNamespaceLabel: "true"}}}
	disabled := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns"}}

	if !p.Create(event.CreateEvent{Object: enabled}) {
		t.Fatal("expected namespace created with label to be admitted")
	}
	if p.Create(event.CreateEvent{Object: disabled}) {
		t.Fatal("expected namespace created without label to be ignored")
	}
	if !p.Update(event.UpdateEvent{ObjectOld: disabled, ObjectNew: enabled}) {
		t.Fatal("expected namespace opting in to be admitted")
	}
	if p.Update(event.UpdateEvent{ObjectOld: enabled, ObjectNew: disabled}) {
		t.Fatal("expected namespace opting out not to trigger opt-in work")
	}
	if p.Update(event.UpdateEvent{ObjectOld: enabled, ObjectNew: enabled}) {
		t.Fatal("expected unrelated namespace update to be ignored")
	}
}

func TestNamespaceMappersEnqueueExistingCRs(t *testing.T) {
	scheme := namespaceFilterTestScheme(t)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant"}}
	kbsConfig := &confidentialcontainersorgv1alpha1.KbsConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "kbs", Namespace: "tenant"},
	}
	trusteeConfig := &confidentialcontainersorgv1alpha1.TrusteeConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "trustee", Namespace: "tenant"},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ns, kbsConfig, trusteeConfig).Build()

	kbsMapper, err := namespaceToKbsConfigMapper(c, logr.Discard())
	if err != nil {
		t.Fatalf("namespaceToKbsConfigMapper returned error: %v", err)
	}
	reqs := kbsMapper(context.Background(), ns)
	if len(reqs) != 1 || reqs[0].NamespacedName != (types.NamespacedName{Namespace: "tenant", Name: "kbs"}) {
		t.Fatalf("unexpected KbsConfig requests: %+v", reqs)
	}

	trusteeMapper, err := namespaceToTrusteeConfigMapper(c, logr.Discard())
	if err != nil {
		t.Fatalf("namespaceToTrusteeConfigMapper returned error: %v", err)
	}
	reqs = trusteeMapper(context.Background(), ns)
	if len(reqs) != 1 || reqs[0].NamespacedName != (types.NamespacedName{Namespace: "tenant", Name: "trustee"}) {
		t.Fatalf("unexpected TrusteeConfig requests: %+v", reqs)
	}
}

func TestReconcileKbsConfig_SkipsUnlabeledNamespace(t *testing.T) {
	scheme := namespaceFilterTestScheme(t)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant"}}
	kbsConfig := &confidentialcontainersorgv1alpha1.KbsConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "kbs", Namespace: "tenant"},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ns, kbsConfig).Build()

	r := &KbsConfigReconciler{
		Client:    c,
		Scheme:    scheme,
		Recorder:  &events.FakeRecorder{},
		log:       logr.Discard(),
		WatchMode: WatchModeMultiNamespace,
	}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "tenant", Name: "kbs"},
	}); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}

	deployment := &appsv1.Deployment{}
	err := c.Get(context.Background(), client.ObjectKey{Namespace: "tenant", Name: KbsDeploymentName}, deployment)
	if err == nil {
		t.Fatal("expected no Deployment to be created in an unlabeled namespace")
	}
}

func TestReconcileKbsConfig_DeletionCleanupAfterOptOut(t *testing.T) {
	scheme := namespaceFilterTestScheme(t)
	now := metav1.Now()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant"}}
	kbsConfig := &confidentialcontainersorgv1alpha1.KbsConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "kbs",
			Namespace:         "tenant",
			Finalizers:        []string{KbsFinalizerName},
			DeletionTimestamp: &now,
		},
	}
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: KbsDeploymentName, Namespace: "tenant"},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ns, kbsConfig, deployment).Build()

	r := &KbsConfigReconciler{
		Client:    c,
		Scheme:    scheme,
		Recorder:  &events.FakeRecorder{},
		log:       logr.Discard(),
		WatchMode: WatchModeMultiNamespace,
	}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "tenant", Name: "kbs"},
	}); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}

	got := &appsv1.Deployment{}
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: "tenant", Name: KbsDeploymentName}, got); err == nil {
		t.Fatal("expected managed Deployment to be deleted during finalization")
	}
	gotKbsConfig := &confidentialcontainersorgv1alpha1.KbsConfig{}
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: "tenant", Name: "kbs"}, gotKbsConfig); err == nil {
		if contains(gotKbsConfig.GetFinalizers(), KbsFinalizerName) {
			t.Fatal("expected finalizer to be removed during deletion cleanup")
		}
	}
}

func TestReconcileTrusteeConfig_SkipsUnlabeledNamespace(t *testing.T) {
	scheme := namespaceFilterTestScheme(t)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant"}}
	trusteeConfig := &confidentialcontainersorgv1alpha1.TrusteeConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "trustee", Namespace: "tenant"},
		Spec: confidentialcontainersorgv1alpha1.TrusteeConfigSpec{
			Profile: confidentialcontainersorgv1alpha1.ProfileTypePermissive,
		},
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(ns, trusteeConfig).
		WithStatusSubresource(trusteeConfig).
		Build()

	r := &TrusteeConfigReconciler{
		Client:    c,
		Scheme:    scheme,
		WatchMode: WatchModeMultiNamespace,
	}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "tenant", Name: "trustee"},
	}); err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}

	kbsConfig := &confidentialcontainersorgv1alpha1.KbsConfig{}
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: "tenant", Name: trusteeConfig.Name + "-kbs-config"}, kbsConfig); err == nil {
		t.Fatal("expected no KbsConfig to be created in an unlabeled namespace")
	}
}
