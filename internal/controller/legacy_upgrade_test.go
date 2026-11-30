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
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	confidentialcontainersorgv1alpha1 "github.com/confidential-containers/trustee-operator/api/v1alpha1"
)

// An operator-only upgrade must not change the Pod template of a legacy
// operand, regardless of which controller reconciles first. In particular, the
// KbsConfig controller may record the legacy decision and update the Deployment
// before the TrusteeConfig controller looks at it, and the TrusteeConfig must
// still honor that decision instead of writing a default trusteeVersion.
//
// The test covers both deployment types because the microservices images
// (AS/RVPS) and the secret-converter init container are separate rollout paths
// in addition to the KBS image itself.
func TestLegacyUpgrade_PreservesPodTemplateRegardlessOfReconcileOrder(t *testing.T) {
	deploymentTypes := []confidentialcontainersorgv1alpha1.DeploymentType{
		confidentialcontainersorgv1alpha1.DeploymentTypeAllInOne,
		confidentialcontainersorgv1alpha1.DeploymentTypeMicroservices,
	}
	orders := []string{"trusteeconfig-first", "kbsconfig-first"}

	for _, deploymentType := range deploymentTypes {
		for _, order := range orders {
			deploymentType := deploymentType
			order := order
			t.Run(string(deploymentType)+"/"+order, func(t *testing.T) {
				testLegacyUpgradePodTemplate(t, deploymentType, order)
			})
		}
	}
}

func testLegacyUpgradePodTemplate(t *testing.T, deploymentType confidentialcontainersorgv1alpha1.DeploymentType, order string) {
	t.Helper()

	ctx := context.Background()
	scheme := pinnedVersionTestScheme(t)

	configMapNames := []string{"kbs-config"}
	secretNames := []string{"auth-secret"}
	if deploymentType == confidentialcontainersorgv1alpha1.DeploymentTypeMicroservices {
		configMapNames = append(configMapNames, "as-config", "rvps-config")
	}

	objects := []client.Object{}
	for _, name := range configMapNames {
		objects = append(objects, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testVANamespace},
			Data:       map[string]string{"config": "old"},
		})
	}
	for _, name := range secretNames {
		objects = append(objects, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testVANamespace},
		})
	}

	trusteeConfig := &confidentialcontainersorgv1alpha1.TrusteeConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "trusteeconfig",
			Namespace: testVANamespace,
			UID:       "trustee-uid",
		},
		Spec: confidentialcontainersorgv1alpha1.TrusteeConfigSpec{
			Profile: confidentialcontainersorgv1alpha1.ProfileTypePermissive,
		},
	}
	kbsConfig := &confidentialcontainersorgv1alpha1.KbsConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      trusteeConfig.Name + "-kbs-config",
			Namespace: testVANamespace,
			UID:       "kbs-uid",
		},
		Spec: confidentialcontainersorgv1alpha1.KbsConfigSpec{
			// No TrusteeVersion: this is a pre-upgrade legacy configuration.
			KbsDeploymentType: deploymentType,
			KbsConfigMapName:  "kbs-config",
			KbsAuthSecretName: "auth-secret",
		},
	}
	if deploymentType == confidentialcontainersorgv1alpha1.DeploymentTypeMicroservices {
		kbsConfig.Spec.KbsAsConfigMapName = "as-config"
		kbsConfig.Spec.KbsRvpsConfigMapName = "rvps-config"
	}
	objects = append(objects, trusteeConfig, kbsConfig)

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objects...).
		WithStatusSubresource(trusteeConfig).
		Build()

	// Build the pre-upgrade Deployment with the old operator's images. Its Pod
	// template is the baseline that must survive the upgrade byte for byte.
	setOperandImages(t, "old")
	initialKbsConfig := &confidentialcontainersorgv1alpha1.KbsConfig{}
	if err := fakeClient.Get(ctx, client.ObjectKeyFromObject(kbsConfig), initialKbsConfig); err != nil {
		t.Fatalf("failed to get KbsConfig: %v", err)
	}
	initialReconciler := &KbsConfigReconciler{
		Client:    fakeClient,
		Scheme:    scheme,
		Recorder:  &events.FakeRecorder{},
		kbsConfig: initialKbsConfig,
		log:       logr.Discard(),
		namespace: testVANamespace,
	}
	oldDeployment, err := initialReconciler.newKbsDeployment(ctx)
	if err != nil {
		t.Fatalf("failed to build pre-upgrade deployment: %v", err)
	}
	// A pre-upgrade Deployment predates version selection.
	delete(oldDeployment.Annotations, KbsDeploymentVersionSelectionAnnotation)
	if err := fakeClient.Create(ctx, oldDeployment); err != nil {
		t.Fatalf("failed to create pre-upgrade deployment: %v", err)
	}

	before := &appsv1.Deployment{}
	if err := fakeClient.Get(ctx, client.ObjectKeyFromObject(oldDeployment), before); err != nil {
		t.Fatalf("failed to get pre-upgrade deployment: %v", err)
	}
	expectedTemplate := before.Spec.Template.DeepCopy()

	// The upgraded operator ships newer images for every container.
	setOperandImages(t, "new")

	reconcileTrusteeConfig := func() {
		r := &TrusteeConfigReconciler{
			Client:    fakeClient,
			Scheme:    scheme,
			log:       logr.Discard(),
			namespace: testVANamespace,
		}
		if _, err := r.Reconcile(ctx, ctrl.Request{
			NamespacedName: types.NamespacedName{Namespace: trusteeConfig.Namespace, Name: trusteeConfig.Name},
		}); err != nil {
			t.Fatalf("TrusteeConfig reconcile failed: %v", err)
		}
	}
	reconcileKbsConfig := func() {
		current := &confidentialcontainersorgv1alpha1.KbsConfig{}
		if err := fakeClient.Get(ctx, client.ObjectKeyFromObject(kbsConfig), current); err != nil {
			t.Fatalf("failed to get KbsConfig: %v", err)
		}
		r := &KbsConfigReconciler{
			Client:    fakeClient,
			Scheme:    scheme,
			Recorder:  &events.FakeRecorder{},
			kbsConfig: current,
			log:       logr.Discard(),
			namespace: testVANamespace,
		}
		if _, err := r.deployOrUpdateKbsDeployment(ctx); err != nil {
			t.Fatalf("KbsConfig deployment reconcile failed: %v", err)
		}
	}

	// Run two rounds in the selected order. The second round catches a
	// TrusteeConfig that would rewrite the child after the KbsConfig controller
	// has recorded the legacy decision and touched the Deployment (and vice
	// versa).
	if order == "trusteeconfig-first" {
		reconcileTrusteeConfig()
		reconcileKbsConfig()
		reconcileTrusteeConfig()
		reconcileKbsConfig()
	} else {
		reconcileKbsConfig()
		reconcileTrusteeConfig()
		reconcileKbsConfig()
		reconcileTrusteeConfig()
	}

	gotDeployment := &appsv1.Deployment{}
	if err := fakeClient.Get(ctx, client.ObjectKeyFromObject(oldDeployment), gotDeployment); err != nil {
		t.Fatalf("failed to get upgraded deployment: %v", err)
	}
	if !apiequality.Semantic.DeepEqual(gotDeployment.Spec.Template, *expectedTemplate) {
		t.Fatalf("legacy operand Pod template changed during operator-only upgrade:\nbefore: %#v\nafter:  %#v",
			*expectedTemplate, gotDeployment.Spec.Template)
	}

	gotKbsConfig := &confidentialcontainersorgv1alpha1.KbsConfig{}
	if err := fakeClient.Get(ctx, client.ObjectKeyFromObject(kbsConfig), gotKbsConfig); err != nil {
		t.Fatalf("failed to get KbsConfig: %v", err)
	}
	if gotKbsConfig.Spec.TrusteeVersion != "" {
		t.Fatalf("legacy KbsConfig was opted into version management with trusteeVersion %q", gotKbsConfig.Spec.TrusteeVersion)
	}
	if gotKbsConfig.Annotations[LegacyOperandAnnotation] != "true" {
		t.Fatalf("expected the KbsConfig controller to record the legacy decision, got annotations %v", gotKbsConfig.Annotations)
	}

	gotTrusteeConfig := &confidentialcontainersorgv1alpha1.TrusteeConfig{}
	if err := fakeClient.Get(ctx, client.ObjectKeyFromObject(trusteeConfig), gotTrusteeConfig); err != nil {
		t.Fatalf("failed to get TrusteeConfig: %v", err)
	}
	if gotTrusteeConfig.Annotations[LegacyOperandAnnotation] != "true" {
		t.Fatalf("expected the TrusteeConfig controller to record the legacy decision, got annotations %v", gotTrusteeConfig.Annotations)
	}
}

func setOperandImages(t *testing.T, version string) {
	t.Helper()

	t.Setenv("KBS_IMAGE_NAME", "registry.example.com/kbs:"+version)
	t.Setenv("KBS_IMAGE_NAME_MICROSERVICES", "registry.example.com/kbs-microservices:"+version)
	t.Setenv("AS_IMAGE_NAME", "registry.example.com/as:"+version)
	t.Setenv("RVPS_IMAGE_NAME", "registry.example.com/rvps:"+version)
	t.Setenv("OPERATOR_IMAGE_NAME", "registry.example.com/operator:"+version)
}
