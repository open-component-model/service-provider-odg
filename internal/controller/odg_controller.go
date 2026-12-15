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

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	clustersv1alpha1 "github.com/openmcp-project/openmcp-operator/api/clusters/v1alpha1"
	commonapi "github.com/openmcp-project/openmcp-operator/api/common"
	libutils "github.com/openmcp-project/openmcp-operator/lib/utils"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"

	"github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/openmcp-project/controller-utils/pkg/clusters"
	clusteraccess "github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider/clusteraccess"
	"github.com/openmcp-project/openmcp-operator/lib/clusteraccess/advanced"

	"github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	apiv1alpha1 "github.com/open-component-model/service-provider-odg/api/v1alpha1"
)

// ODGReconciler reconciles a ODG object
type ODGReconciler struct {
	// OnboardingCluster is the cluster where this controller watches ODG resources and reacts to their changes.
	OnboardingCluster *clusters.Cluster
	// PlatformCluster is the cluster where this controller is deployed and configured.
	PlatformCluster *clusters.Cluster
	// PodNamespace is the namespace where this controller is deployed in.
	PodNamespace string
	// ProviderName is the name of the service provider.
	ProviderName string
}

const (
	// conditionReasonError is the Ready condition reason used when a reconcile step fails.
	conditionReasonError = "ReconcileError"

	// OdgSystemNamespacePrefix is the namespace prefix on the target cluster to deploy ODG components into.
	OdgSystemNamespacePrefix = "odg-system"

	// requestSuffixWorkload is the suffix used for the access request of the workload cluster.
	// Must match the local name passed to advanced.NewClusterRequest in main.go ("wl-odg").
	requestSuffixWorkload = "--wl-odg"

	// helmValuesSuffix is the suffix used for the name of the secrets containing the Helm values
	helmValuesSuffix = "-values"

	// ociRepositoryKind and helmReleaseKind are used for status resource entries.
	ociRepositoryKind = "OCIRepository"
	helmReleaseKind   = "HelmRelease"

	// managedByLabel is set on all objects created by this controller to distinguish them from
	// objects created by other service providers in the same tenant namespace.
	managedByLabel      = "app.kubernetes.io/managed-by"
	managedByLabelValue = "service-provider-odg"

	// progressCheckInterval is how long to wait before checking the managed resources again while they are not ready.
	// Status changes of the managed resources don't trigger a reconcile. The runtime's own requeue is
	// ProviderConfig.PollInterval() today and becomes ~30m with openmcp-project/opencontrolplane-runtime#90.
	progressCheckInterval = 10 * time.Second
)

// CreateOrUpdate is called on every add or update event
func (r *ODGReconciler) CreateOrUpdate(ctx context.Context, svcobj *apiv1alpha1.ODG, providerConfig *apiv1alpha1.ProviderConfig, clusters clusteraccess.ClusterContext) (ctrl.Result, error) {
	l := logf.FromContext(ctx)
	serviceprovider.StatusProgressing(svcobj, "Reconciling", "Reconcile in progress")

	tenantNamespace, err := libutils.StableMCPNamespace(svcobj.Name, svcobj.Namespace)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to determine stable namespace for ODG instance: %w", err)
	}

	if err := r.ensureTenantNamespace(ctx, tenantNamespace); err != nil {
		serviceprovider.StatusProgressing(svcobj, conditionReasonError, err.Error())
		return ctrl.Result{}, err
	}

	domainSuffix, err := r.workloadShootDomainSuffix(ctx, tenantNamespace, svcobj.Name)
	if err != nil {
		serviceprovider.StatusProgressing(svcobj, conditionReasonError, err.Error())
		return ctrl.Result{}, err
	}

	if err := r.syncExtensionsFromBootstrapping(ctx, svcobj, providerConfig); err != nil {
		serviceprovider.StatusProgressing(svcobj, conditionReasonError, err.Error())
		return ctrl.Result{}, err
	}

	resources, allReady, err := r.reconcileCharts(ctx, svcobj, providerConfig, tenantNamespace, domainSuffix, clusters)
	if err != nil {
		serviceprovider.StatusProgressing(svcobj, conditionReasonError, err.Error())
		return ctrl.Result{}, err
	}

	if err := r.deleteRemovedCharts(ctx, tenantNamespace, providerConfig.Spec.Charts); err != nil {
		serviceprovider.StatusProgressing(svcobj, conditionReasonError, err.Error())
		return ctrl.Result{}, err
	}

	l.Info("Done reconciling ODG resource", "odgName", svcobj.Name)

	svcobj.Status.Resources = resources
	return readinessResult(svcobj, allReady, resources, domainSuffix), nil
}

// readinessResult sets the status of the ODG object from its managed resources and returns when to
// check them again.
func readinessResult(svcobj *apiv1alpha1.ODG, allReady bool, resources []apiv1alpha1.ManagedResource, domainSuffix string) ctrl.Result {
	switch {
	case allReady:
		svcobj.Status.DeliveryServiceURL = "https://delivery-service" + domainSuffix
		svcobj.Status.DeliveryDashboardURL = "https://delivery-dashboard" + domainSuffix
		serviceprovider.StatusReady(svcobj)
		return ctrl.Result{}
	case anyResource(resources, func(res apiv1alpha1.ManagedResource) bool {
		return res.Kind == ociRepositoryKind && res.Phase == apiv1alpha1.Failed
	}):
		// Each HelmRelease installs from its OCIRepository, so the dependency runs source -> release.
		// A stalled source can't be cleared from downstream: a HelmRelease that is still progressing is
		// only waiting on a dead source. Report the stall instead of polling it forever as Progressing.
		serviceprovider.StatusProgressing(svcobj, "Stalled", "Managed resources are stalled and need a change to recover")
		return ctrl.Result{}
	case anyResource(resources, func(res apiv1alpha1.ManagedResource) bool { return res.Phase == apiv1alpha1.Progressing }):
		// A resource that is still progressing can clear another one's failure, e.g. a new chart
		// version from the OCIRepository makes helm-controller retry a stalled HelmRelease.
		serviceprovider.StatusProgressing(svcobj, "Reconciling", "Waiting for managed resources to become ready")
		return ctrl.Result{RequeueAfter: progressCheckInterval}
	default:
		// Flux has stopped retrying, so polling won't change anything. A spec change of the ODG object
		// triggers a reconcile; otherwise the runtime's default requeue checks again.
		serviceprovider.StatusProgressing(svcobj, "Stalled", "Managed resources are stalled and need a change to recover")
		return ctrl.Result{}
	}
}

func anyResource(resources []apiv1alpha1.ManagedResource, match func(apiv1alpha1.ManagedResource) bool) bool {
	for _, res := range resources {
		if match(res) {
			return true
		}
	}
	return false
}

// workloadShootDomainSuffix fetches the workload Cluster resource on the platform cluster and
// returns .status.providerStatus.shoot.spec.dns.domain
func (r *ODGReconciler) workloadShootDomainSuffix(ctx context.Context, tenantNamespace, objectName string) (string, error) {
	clusterRef, err := r.workloadClusterRef(ctx, tenantNamespace, objectName)
	if err != nil {
		return "", err
	}

	cluster := &clustersv1alpha1.Cluster{}
	if err := r.PlatformCluster.Client().Get(ctx, client.ObjectKey{Name: clusterRef.Name, Namespace: clusterRef.Namespace}, cluster); err != nil {
		return "", fmt.Errorf("failed to get workload Cluster %q: %w", clusterRef.Name, err)
	}
	if cluster.Status.ProviderStatus == nil {
		return "", fmt.Errorf("the Cluster providerStatus is empty")
	}

	var providerStatus struct {
		Shoot struct {
			Spec struct {
				DNS struct {
					Domain string `json:"domain"`
				} `json:"dns"`
			} `json:"spec"`
		} `json:"shoot"`
	}
	if err := cluster.Status.GetProviderStatus(&providerStatus); err != nil {
		return "", fmt.Errorf("failed to parse workload Cluster providerStatus: %w", err)
	}

	domain := providerStatus.Shoot.Spec.DNS.Domain
	if domain == "" {
		return "", nil
	}
	return "." + domain, nil
}

// workloadClusterRef resolves the workload Cluster reference from the workload AccessRequest
func (r *ODGReconciler) workloadClusterRef(ctx context.Context, tenantNamespace, objectName string) (*commonapi.ObjectReference, error) {
	ar := &clustersv1alpha1.AccessRequest{
		ObjectMeta: metav1.ObjectMeta{
			Name:      stableRequestNameFromLocalName(r.ProviderName, objectName) + requestSuffixWorkload,
			Namespace: tenantNamespace,
		},
	}
	if err := r.PlatformCluster.Client().Get(ctx, client.ObjectKeyFromObject(ar), ar); err != nil {
		return nil, fmt.Errorf("failed to get Workload AccessRequest: %w", err)
	}

	if ar.Spec.ClusterRef != nil {
		return ar.Spec.ClusterRef, nil
	}
	return nil, fmt.Errorf("workload AccessRequest has no clusterRef")
}

func (r *ODGReconciler) reconcileCharts(ctx context.Context, svcobj *apiv1alpha1.ODG, providerConfig *apiv1alpha1.ProviderConfig, tenantNamespace, domainSuffix string, clusters clusteraccess.ClusterContext) ([]apiv1alpha1.ManagedResource, bool, error) {
	allReady := true
	var resources []apiv1alpha1.ManagedResource
	for _, chart := range providerConfig.Spec.Charts {
		chartResources, err := r.reconcileChart(ctx, svcobj, chart, tenantNamespace, domainSuffix, clusters)
		if err != nil {
			return nil, false, err
		}
		for _, res := range chartResources {
			if res.Phase != apiv1alpha1.Ready {
				allReady = false
			}
		}
		resources = append(resources, chartResources...)
	}
	return resources, allReady, nil
}

func (r *ODGReconciler) reconcileChart(ctx context.Context, svcobj *apiv1alpha1.ODG, chart apiv1alpha1.ODGChart, tenantNamespace, domainSuffix string, clusters clusteraccess.ClusterContext) ([]apiv1alpha1.ManagedResource, error) {
	odgNamespace := StableODGNamespace(svcobj.Namespace, svcobj.Name)

	if err := r.replicateChartPullSecret(ctx, chart.ChartPullSecretName, types.NamespacedName{Name: chart.ChartPullSecretName, Namespace: tenantNamespace}); err != nil {
		return nil, fmt.Errorf("failed to replicate chart pull secret: %w", err)
	}

	ociRepo, err := r.createOrUpdateOCIRepository(ctx, chart.ChartName, apiv1alpha1.EnsureOCIScheme(*chart.ChartURL), chart.ChartVersion, chart.ChartPullSecretName, tenantNamespace)
	if err != nil {
		return nil, fmt.Errorf("failed to reconcile OCI Repository: %w", err)
	}

	if err := r.replicateWorkloadImagePullSecrets(ctx, clusters.WorkloadCluster, chart.ChartPullSecretName, odgNamespace); err != nil {
		return nil, fmt.Errorf("failed to replicate workload cluster image pull secrets: %w", err)
	}

	helmValues := chart.HelmValues
	if chart.ChartName == "bootstrapping" {
		var err error
		helmValues, err = r.mergeODGConfiguration(ctx, helmValues, svcobj)
		if err != nil {
			return nil, fmt.Errorf("failed to merge ODG configuration into helm values: %w", err)
		}
	}

	if helmValues != nil {
		// helmValues.Raw is JSON; encoding/json HTML-escapes < and > to literal \u003c/\u003e.
		// Use raw string literals so Go does not re-interpret the backslash sequences.
		raw := strings.NewReplacer(
			`\u003cworkload-shoot-domain-placeholder\u003e`, domainSuffix,
		).Replace(string(helmValues.Raw))
		helmValues = &apiextensionsv1.JSON{Raw: []byte(raw)}
	}

	valuesSecretName := chart.ChartName + helmValuesSuffix
	if err := r.createOrUpdateValuesSecret(ctx, valuesSecretName, tenantNamespace, helmValues); err != nil {
		return nil, fmt.Errorf("failed to write helm values secret: %w", err)
	}

	helmRel, err := r.createOrUpdateHelmRelease(ctx, chart.ChartName, tenantNamespace, odgNamespace, valuesSecretName, svcobj)
	if err != nil {
		return nil, fmt.Errorf("failed to reconcile HelmRelease: %w", err)
	}

	ociPhase, ociMsg := resourceStatus(ociRepo.Generation, ociRepo.Status.Conditions)
	hrPhase, hrMsg := helmReleaseStatus(helmRel, ociRepo)

	return []apiv1alpha1.ManagedResource{
		{
			TypedObjectReference: corev1.TypedObjectReference{
				APIGroup:  stringPtr(sourcev1.GroupVersion.Group),
				Kind:      ociRepositoryKind,
				Name:      chart.ChartName,
				Namespace: &tenantNamespace,
			},
			Phase:    ociPhase,
			Message:  ociMsg,
			Location: apiv1alpha1.PlatformCluster,
		},
		{
			TypedObjectReference: corev1.TypedObjectReference{
				Kind:      "Secret",
				Name:      valuesSecretName,
				Namespace: &tenantNamespace,
			},
			Phase:    apiv1alpha1.Ready,
			Location: apiv1alpha1.PlatformCluster,
		},
		{
			TypedObjectReference: corev1.TypedObjectReference{
				APIGroup:  stringPtr(helmv2.GroupVersion.Group),
				Kind:      helmReleaseKind,
				Name:      chart.ChartName,
				Namespace: &tenantNamespace,
			},
			Phase:    hrPhase,
			Message:  hrMsg,
			Location: apiv1alpha1.PlatformCluster,
		},
	}, nil
}

// Delete is called on every delete event
func (r *ODGReconciler) Delete(ctx context.Context, obj *apiv1alpha1.ODG, providerConfig *apiv1alpha1.ProviderConfig, clusters clusteraccess.ClusterContext) (ctrl.Result, error) {
	serviceprovider.StatusTerminating(obj)

	tenantNamespace, err := libutils.StableMCPNamespace(obj.Name, obj.Namespace)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to determine stable namespace for ODG instance: %w", err)
	}
	obj.Status.Resources = managedResources(tenantNamespace, providerConfig.Spec.Charts, apiv1alpha1.Terminating)

	var objects []client.Object
	for _, chart := range providerConfig.Spec.Charts {
		objects = append(objects,
			&sourcev1.OCIRepository{
				ObjectMeta: metav1.ObjectMeta{Name: chart.ChartName, Namespace: tenantNamespace},
			},
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: chart.ChartName + helmValuesSuffix, Namespace: tenantNamespace},
			},
			&helmv2.HelmRelease{
				ObjectMeta: metav1.ObjectMeta{Name: chart.ChartName, Namespace: tenantNamespace},
			},
		)
	}

	platformObjectsExist := false
	for _, managedObj := range objects {
		if err := r.PlatformCluster.Client().Delete(ctx, managedObj); client.IgnoreNotFound(err) != nil {
			serviceprovider.StatusTerminatingWithReason(obj, conditionReasonError, err.Error())
			return ctrl.Result{}, fmt.Errorf("delete object failed: %w", err)
		}
		if err := r.PlatformCluster.Client().Get(ctx, client.ObjectKeyFromObject(managedObj), managedObj); !apierrors.IsNotFound(err) {
			platformObjectsExist = true
		}
	}

	if platformObjectsExist {
		return ctrl.Result{
			RequeueAfter: time.Second * 5,
		}, nil
	}

	if clusters.WorkloadCluster != nil {
		odgNamespace := StableODGNamespace(obj.Namespace, obj.Name)
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: odgNamespace}}
		if err := clusters.WorkloadCluster.Client().Delete(ctx, ns); client.IgnoreNotFound(err) != nil {
			serviceprovider.StatusTerminatingWithReason(obj, conditionReasonError, err.Error())
			return ctrl.Result{}, fmt.Errorf("failed to delete odg namespace %q: %w", odgNamespace, err)
		}
		if err := clusters.WorkloadCluster.Client().Get(ctx, client.ObjectKey{Name: odgNamespace}, ns); !apierrors.IsNotFound(err) {
			return ctrl.Result{
				RequeueAfter: time.Second * 5,
			}, nil
		}
	}

	obj.Status.Resources = nil
	serviceprovider.StatusReady(obj)
	return ctrl.Result{}, nil
}

// IsReferencedSecret returns true if the given secret should trigger
// reconciliation. See serviceprovider.SecretWatcher for details.
//
//revive:disable:unused-parameter
func (r *ODGReconciler) IsReferencedSecret(ctx context.Context, secret *corev1.Secret, pc *apiv1alpha1.ProviderConfig) bool {
	if pc == nil {
		return false
	}
	// TODO: Check if the secret is referenced in the provider config, for example:
	// for _, ref := range pc.Spec.ImagePullSecrets {
	//     if ref.Name == secret.Name {
	//         return true
	//     }
	// }
	return false
}

func createOciRepository(name, chartURL, secretName, chartVersion, namespace string) *sourcev1.OCIRepository {
	var secretRef *meta.LocalObjectReference
	if secretName != "" {
		secretRef = &meta.LocalObjectReference{Name: secretName}
	}

	return &sourcev1.OCIRepository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    map[string]string{managedByLabel: managedByLabelValue},
		},
		Spec: sourcev1.OCIRepositorySpec{
			Interval:  metav1.Duration{Duration: time.Minute},
			URL:       chartURL,
			SecretRef: secretRef,
			Reference: &sourcev1.OCIRepositoryRef{
				Tag: chartVersion,
			},
		},
	}
}

func (r *ODGReconciler) createOrUpdateOCIRepository(ctx context.Context, name, chartURL, chartVersion, secretName, namespace string) (*sourcev1.OCIRepository, error) {
	ociRepository := createOciRepository(name, chartURL, secretName, chartVersion, namespace)
	managedObj := &sourcev1.OCIRepository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ociRepository.Name,
			Namespace: namespace,
		},
	}
	l := logf.FromContext(ctx)
	l.Info("creating OCI Repository", "object", ociRepository)
	if _, err := ctrl.CreateOrUpdate(ctx, r.PlatformCluster.Client(), managedObj, func() error {
		managedObj.Labels = map[string]string{managedByLabel: managedByLabelValue}
		managedObj.Spec = ociRepository.Spec
		return nil
	}); err != nil {
		return nil, err
	}

	return managedObj, nil
}

// replicateChartPullSecret copies the named secret from the controller's namespace into the
// tenant namespace on the platform cluster, where the OCIRepository references it.
func (r *ODGReconciler) replicateChartPullSecret(ctx context.Context, secretName string, target types.NamespacedName) error {
	if secretName == "" {
		return nil
	}
	platformClient := r.PlatformCluster.Client()

	sourceSecret := &corev1.Secret{}
	sourceKey := client.ObjectKey{Name: secretName, Namespace: r.PodNamespace}
	if err := platformClient.Get(ctx, sourceKey, sourceSecret); err != nil {
		return fmt.Errorf("failed to get chart pull secret %q from namespace %q: %w", secretName, r.PodNamespace, err)
	}

	targetSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      target.Name,
			Namespace: target.Namespace,
		},
	}
	if _, err := ctrl.CreateOrUpdate(ctx, platformClient, targetSecret, func() error {
		targetSecret.Data = sourceSecret.Data
		targetSecret.Type = sourceSecret.Type
		return nil
	}); err != nil {
		return fmt.Errorf("failed to replicate chart pull secret %q to namespace %q: %w", secretName, target.Namespace, err)
	}

	return nil
}

// ensureTenantNamespace ensures the tenant namespace exists on the platform cluster.
func (r *ODGReconciler) ensureTenantNamespace(ctx context.Context, tenantNamespace string) error {
	l := logf.FromContext(ctx)
	tenantNs := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: tenantNamespace,
		},
	}
	if err := r.PlatformCluster.Client().Get(ctx, client.ObjectKey{Name: tenantNamespace}, tenantNs); err != nil {
		if apierrors.IsNotFound(err) {
			if err := r.PlatformCluster.Client().Create(ctx, tenantNs); err != nil {
				return fmt.Errorf("failed to create tenant namespace %q: %w", tenantNamespace, err)
			}
			l.Info("Created tenant namespace on platform cluster", "namespace", tenantNamespace)
		} else {
			return fmt.Errorf("failed to check tenant namespace %q: %w", tenantNamespace, err)
		}
	}
	return nil
}

func (r *ODGReconciler) replicateWorkloadImagePullSecrets(ctx context.Context, workloadCluster *clusters.Cluster, secretName, odgNamespace string) error {
	if secretName == "" {
		return nil
	}

	if workloadCluster == nil {
		return nil
	}

	platformClient := r.PlatformCluster.Client()
	workloadClient := workloadCluster.Client()

	sourceSecret := &corev1.Secret{}
	sourceKey := client.ObjectKey{Name: secretName, Namespace: r.PodNamespace}

	if err := platformClient.Get(ctx, sourceKey, sourceSecret); err != nil {
		return fmt.Errorf("failed to get chart pull secret %q from namespace %q: %w", secretName, r.PodNamespace, err)
	}

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: odgNamespace}}
	if err := workloadClient.Get(ctx, client.ObjectKey{Name: odgNamespace}, ns); apierrors.IsNotFound(err) {
		if err := workloadClient.Create(ctx, ns); err != nil {
			return fmt.Errorf("failed to create namespace %q on workload cluster: %w", odgNamespace, err)
		}
	} else if err != nil {
		return fmt.Errorf("failed to check namespace %q on workload cluster: %w", odgNamespace, err)
	}

	targetSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: odgNamespace,
		},
	}

	if _, err := ctrl.CreateOrUpdate(ctx, workloadClient, targetSecret, func() error {
		targetSecret.Data = sourceSecret.Data
		targetSecret.Type = sourceSecret.Type
		return nil
	}); err != nil {
		return fmt.Errorf("failed to replicate chart pull secret %q to namespace %q: %w", secretName, odgNamespace, err)
	}

	return nil
}

func (r *ODGReconciler) createOrUpdateValuesSecret(ctx context.Context, name, namespace string, values *apiextensionsv1.JSON) error {
	var raw []byte
	if values != nil {
		raw = values.Raw
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
	}
	_, err := ctrl.CreateOrUpdate(ctx, r.PlatformCluster.Client(), secret, func() error {
		secret.Labels = map[string]string{managedByLabel: managedByLabelValue}
		secret.Data = map[string][]byte{"values.yaml": raw}
		return nil
	})
	return err
}

func (r *ODGReconciler) createOrUpdateHelmRelease(ctx context.Context, name, tenantNamespace, odgNamespace, valuesSecretName string, svcobj *apiv1alpha1.ODG) (*helmv2.HelmRelease, error) {
	helmRelease, err := r.createHelmRelease(ctx, name, tenantNamespace, odgNamespace, valuesSecretName, svcobj)
	if err != nil {
		return nil, fmt.Errorf("failed to create helm release: %w", err)
	}
	managedObj := &helmv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      helmRelease.Name,
			Namespace: tenantNamespace,
		},
	}
	l := logf.FromContext(ctx)
	l.Info("creating Helm Release", "object", managedObj)
	if _, err := ctrl.CreateOrUpdate(ctx, r.PlatformCluster.Client(), managedObj, func() error {
		managedObj.Labels = map[string]string{managedByLabel: managedByLabelValue}
		managedObj.Spec = helmRelease.Spec
		return nil
	}); err != nil {
		return nil, err
	}

	return managedObj, nil
}

func (r *ODGReconciler) createHelmRelease(ctx context.Context, name, tenantNamespace, odgNamespace, valuesSecretName string, svcobj *apiv1alpha1.ODG) (*helmv2.HelmRelease, error) {
	fluxConfigRef, err := r.getWorkloadFluxConfig(ctx, tenantNamespace, svcobj.Name)
	if err != nil {
		return nil, fmt.Errorf("failed to get FluxConfig: %w", err)
	}

	return &helmv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: tenantNamespace,
			Labels:    map[string]string{managedByLabel: managedByLabelValue},
		},
		Spec: helmv2.HelmReleaseSpec{
			ReleaseName:      name,
			Interval:         metav1.Duration{Duration: time.Minute},
			TargetNamespace:  odgNamespace,
			StorageNamespace: odgNamespace,
			Install: &helmv2.Install{
				CRDs:            helmv2.Create,
				CreateNamespace: true,
				Timeout:         &metav1.Duration{Duration: 2 * time.Minute},
				Remediation: &helmv2.InstallRemediation{
					Retries: 1,
				},
			},
			Upgrade: &helmv2.Upgrade{
				CRDs:          helmv2.CreateReplace,
				CleanupOnFail: true,
				Remediation: &helmv2.UpgradeRemediation{
					Retries:  3,
					Strategy: remediationStrategyPointer(helmv2.RollbackRemediationStrategy),
				},
			},
			ChartRef: &helmv2.CrossNamespaceSourceReference{
				Kind:      ociRepositoryKind,
				Name:      name,
				Namespace: tenantNamespace,
			},
			ValuesFrom: []helmv2.ValuesReference{{
				Kind: "Secret",
				Name: valuesSecretName,
			}},
			KubeConfig: &meta.KubeConfigReference{
				SecretRef: fluxConfigRef,
			},
		},
	}, nil
}

// stableRequestNameFromLocalName works like StableRequestName but takes a local name directly instead of a reconcile.Request.
func stableRequestNameFromLocalName(controllerName, localName string) string {
	return advanced.StableRequestNameFromLocalName(controllerName, localName, "")
}

func (r *ODGReconciler) getWorkloadFluxConfig(ctx context.Context, namespace, objectName string) (*meta.SecretKeyReference, error) {
	workloadAccessRequest := &clustersv1alpha1.AccessRequest{
		ObjectMeta: metav1.ObjectMeta{
			Name:      stableRequestNameFromLocalName(r.ProviderName, objectName) + requestSuffixWorkload,
			Namespace: namespace,
		},
	}

	if err := r.PlatformCluster.Client().Get(ctx, client.ObjectKeyFromObject(workloadAccessRequest), workloadAccessRequest); err != nil {
		return nil, fmt.Errorf("failed to get Workload AccessRequest: %w", err)
	}

	return &meta.SecretKeyReference{
		Name: workloadAccessRequest.Status.SecretRef.Name,
		Key:  "kubeconfig",
	}, nil
}

// resourceStatus maps a Flux resource's conditions to an InstancePhase.
// Flux stamps the generation it reconciled on each condition. Until the Ready condition carries the
// current generation, it belongs to an older spec, so the resource is Progressing. Otherwise it returns
// Ready with an empty message when ready, Failed with the Stalled condition's message when Flux has
// stopped retrying, and Progressing with the Ready condition's message in all other cases.
func resourceStatus(generation int64, conditions []metav1.Condition) (apiv1alpha1.InstancePhase, string) {
	ready := apimeta.FindStatusCondition(conditions, meta.ReadyCondition)
	if ready == nil {
		return apiv1alpha1.Progressing, ""
	}
	if ready.ObservedGeneration != generation {
		return apiv1alpha1.Progressing, "Waiting for Flux to reconcile the latest changes"
	}
	if ready.Status == metav1.ConditionTrue {
		return apiv1alpha1.Ready, ""
	}
	if stalled := apimeta.FindStatusCondition(conditions, meta.StalledCondition); stalled != nil && stalled.Status == metav1.ConditionTrue {
		return apiv1alpha1.Failed, stalled.Message
	}
	return apiv1alpha1.Progressing, ready.Message
}

// helmReleaseStatus is resourceStatus for a chart's HelmRelease. The chart version is set on the
// OCIRepository, so a version change doesn't change the HelmRelease's generation, and its Ready or Stalled
// condition can still belong to the previous chart. helm-controller records the revision of the artifact it
// last attempted; until that refers to the OCIRepository's current artifact, the HelmRelease is Progressing.
// The message then carries Flux's Ready message when Ready is False, so an error helm-controller hit before
// recording the new revision stays visible.
func helmReleaseStatus(hr *helmv2.HelmRelease, ociRepo *sourcev1.OCIRepository) (apiv1alpha1.InstancePhase, string) {
	phase, msg := resourceStatus(hr.Generation, hr.Status.Conditions)
	if phase == apiv1alpha1.Progressing {
		return phase, msg
	}
	// phase is Ready or Failed, both referring to the chart helm-controller last attempted. If that
	// isn't the OCIRepository's current artifact, the verdict belongs to an older chart the HelmRelease
	// hasn't caught up to yet, so it is still progressing. With no current artifact there is nothing to
	// catch up to, so keep the HelmRelease's own verdict rather than masking a failure as progress.
	// An empty digest with Stalled=True is a stall before any attempt (e.g. an invalid CEL expression), which belongs to the current spec.
	if hr.Status.LastAttemptedRevisionDigest == "" && apimeta.IsStatusConditionTrue(hr.Status.Conditions, meta.StalledCondition) {
		return phase, msg
	}
	if ociRepo.Status.Artifact != nil && !attemptedArtifact(hr.Status.LastAttemptedRevisionDigest, ociRepo.Status.Artifact.Revision) {
		waiting := "Waiting for Flux to apply the current chart"
		if ready := apimeta.FindStatusCondition(hr.Status.Conditions, meta.ReadyCondition); ready != nil && ready.Status == metav1.ConditionFalse && ready.Message != "" {
			waiting += ": " + ready.Message
		}
		return apiv1alpha1.Progressing, waiting
	}
	return phase, msg
}

// artifactDigest returns the digest part of an OCIRepository artifact revision, which is either
// "<tag>@<digest>" or "<digest>".
func artifactDigest(revision string) string {
	if _, digest, found := strings.Cut(revision, "@"); found {
		return digest
	}
	return revision
}

// attemptedArtifact reports whether a HelmRelease's lastAttemptedRevisionDigest refers to the OCIRepository
// artifact revision. helm-controller records only the digest part of "<tag>@<digest>" for a semver tag and the
// whole revision for any other tag (mutateChartWithSourceRevision).
func attemptedArtifact(lastAttemptedRevisionDigest, revision string) bool {
	return lastAttemptedRevisionDigest == revision || lastAttemptedRevisionDigest == artifactDigest(revision)
}

func stringPtr(s string) *string {
	return &s
}

func remediationStrategyPointer(s helmv2.RemediationStrategy) *helmv2.RemediationStrategy {
	return &s
}

// managedResources returns the set of platform-cluster objects this controller
// owns for an ODG instance, tagged with the given lifecycle phase.
func managedResources(tenantNamespace string, charts []apiv1alpha1.ODGChart, phase apiv1alpha1.InstancePhase) []apiv1alpha1.ManagedResource {
	resources := make([]apiv1alpha1.ManagedResource, 0, len(charts)*2)
	for _, chart := range charts {
		resources = append(resources,
			apiv1alpha1.ManagedResource{
				TypedObjectReference: corev1.TypedObjectReference{
					APIGroup:  stringPtr(sourcev1.GroupVersion.Group),
					Kind:      ociRepositoryKind,
					Name:      chart.ChartName,
					Namespace: stringPtr(tenantNamespace),
				},
				Phase:    phase,
				Location: apiv1alpha1.PlatformCluster,
			},
			apiv1alpha1.ManagedResource{
				TypedObjectReference: corev1.TypedObjectReference{
					Kind:      "Secret",
					Name:      chart.ChartName + helmValuesSuffix,
					Namespace: stringPtr(tenantNamespace),
				},
				Phase:    phase,
				Location: apiv1alpha1.PlatformCluster,
			},
			apiv1alpha1.ManagedResource{
				TypedObjectReference: corev1.TypedObjectReference{
					APIGroup:  stringPtr(helmv2.GroupVersion.Group),
					Kind:      helmReleaseKind,
					Name:      chart.ChartName,
					Namespace: stringPtr(tenantNamespace),
				},
				Phase:    phase,
				Location: apiv1alpha1.PlatformCluster,
			},
		)
	}
	return resources
}

// extensionsCfgGatedCharts maps chart names to their extensions_cfg key. Charts in this map
// are skipped (removed from the reconcile set) when their extensions_cfg key is absent or
// has enabled: false in the bootstrapping values.
var extensionsCfgGatedCharts = map[string]string{
	"blackduck":       "blackduck",
	"sla-report":      "sla_violation_profiler",
	"findings-report": "findings_report",
}

// syncExtensionsFromBootstrapping reads the enabled flags from the bootstrapping chart's
// extensions_cfg section, mirrors them (underscore → hyphen key mapping) into the extensions
// chart's helm values, and removes gated charts that are not enabled. It also suppresses the
// in-cluster delivery-db chart when an external PostgreSQL hostname is detected in the
// bootstrapping secrets (see isExternalDatabase).
func (r *ODGReconciler) syncExtensionsFromBootstrapping(ctx context.Context, svcobj *apiv1alpha1.ODG, providerConfig *apiv1alpha1.ProviderConfig) error {
	bootstrapValues, found := findHelmValues(providerConfig, "bootstrapping")
	if !found {
		return nil
	}

	merged, err := r.mergeODGConfiguration(ctx, bootstrapValues, svcobj)
	if err != nil {
		return fmt.Errorf("failed to resolve bootstrapping values for extensions sync: %w", err)
	}
	if merged == nil {
		return nil
	}

	var bootstrapMap map[string]any
	if err := json.Unmarshal(merged.Raw, &bootstrapMap); err != nil {
		return fmt.Errorf("failed to parse bootstrapping helm values: %w", err)
	}

	extCfg, _ := bootstrapMap["extensions_cfg"].(map[string]any)
	providerConfig.Spec.Charts = filterGatedCharts(providerConfig.Spec.Charts, extCfg)
	if isExternalDatabase(bootstrapMap) {
		providerConfig.Spec.Charts = excludeChartByName(providerConfig.Spec.Charts, "delivery-db")
	}
	return applyExtensionsOverlay(providerConfig, extCfg)
}

// findHelmValues returns the HelmValues of the named chart, if present.
func findHelmValues(providerConfig *apiv1alpha1.ProviderConfig, chartName string) (*apiextensionsv1.JSON, bool) {
	for i := range providerConfig.Spec.Charts {
		if providerConfig.Spec.Charts[i].ChartName == chartName {
			return providerConfig.Spec.Charts[i].HelmValues, true
		}
	}
	return nil, false
}

// filterGatedCharts removes charts whose extensions_cfg key is absent or disabled.
func filterGatedCharts(charts []apiv1alpha1.ODGChart, extCfg map[string]any) []apiv1alpha1.ODGChart {
	filtered := make([]apiv1alpha1.ODGChart, 0, len(charts))
	for _, chart := range charts {
		if cfgKey, gated := extensionsCfgGatedCharts[chart.ChartName]; gated && !isExtensionEnabled(extCfg, cfgKey) {
			continue
		}
		filtered = append(filtered, chart)
	}
	return filtered
}

// applyExtensionsOverlay merges the enabled flags from extCfg into the extensions chart's helm values.
func applyExtensionsOverlay(providerConfig *apiv1alpha1.ProviderConfig, extCfg map[string]any) error {
	if extCfg == nil {
		return nil
	}
	extensionsIdx := -1
	for i := range providerConfig.Spec.Charts {
		if providerConfig.Spec.Charts[i].ChartName == "extensions" {
			extensionsIdx = i
			break
		}
	}
	if extensionsIdx < 0 {
		return nil
	}
	extensionsValues := providerConfig.Spec.Charts[extensionsIdx].HelmValues

	// Build enabled overlay for the extensions chart: underscore keys → hyphen keys.
	overlay := make(map[string]any, len(extCfg))
	for key := range extCfg {
		overlay[strings.ReplaceAll(key, "_", "-")] = map[string]any{"enabled": isExtensionEnabled(extCfg, key)}
	}
	if len(overlay) == 0 {
		return nil
	}

	overlayJSON, err := json.Marshal(overlay)
	if err != nil {
		return fmt.Errorf("failed to marshal extensions overlay: %w", err)
	}
	updated, err := mergeHelmValues(extensionsValues, &apiextensionsv1.JSON{Raw: overlayJSON})
	if err != nil {
		return fmt.Errorf("failed to merge extensions enabled flags: %w", err)
	}
	providerConfig.Spec.Charts[extensionsIdx].HelmValues = updated
	return nil
}

// isExtensionEnabled returns true when extCfg has the given key and it is not explicitly disabled.
// Absent key → false. Present without "enabled" field → true. Present with enabled=true → true.
func isExtensionEnabled(extCfg map[string]any, key string) bool {
	if extCfg == nil {
		return false
	}
	m, ok := extCfg[key].(map[string]any)
	if !ok {
		return false
	}
	enabled, exists := m["enabled"].(bool)
	if !exists {
		return true
	}
	return enabled
}

// isExternalDatabase returns true when the merged bootstrapping values contain a
// secrets.delivery-db entry with a non-empty hostname, indicating an external
// (managed) PostgreSQL instance is configured. When true, the caller should
// suppress the in-cluster delivery-db chart (e.g. via excludeChartByName).
func isExternalDatabase(bootstrapMap map[string]any) bool {
	secrets, _ := bootstrapMap["secrets"].(map[string]any)
	deliveryDB, _ := secrets["delivery-db"].(map[string]any)
	for _, v := range deliveryDB {
		raw, err := json.Marshal(v)
		if err != nil {
			continue
		}
		var entry struct {
			Hostname string `json:"hostname"`
		}
		if err := json.Unmarshal(raw, &entry); err != nil {
			continue
		}
		if entry.Hostname != "" {
			return true
		}
	}
	return false
}

// excludeChartByName returns a copy of charts with all entries matching name removed.
func excludeChartByName(charts []apiv1alpha1.ODGChart, name string) []apiv1alpha1.ODGChart {
	result := make([]apiv1alpha1.ODGChart, 0, len(charts))
	for _, c := range charts {
		if c.ChartName != name {
			result = append(result, c)
		}
	}
	return result
}

// deleteRemovedCharts deletes OCIRepository and HelmRelease objects in tenantNamespace
// that are no longer referenced by any chart in the current provider config.
func (r *ODGReconciler) deleteRemovedCharts(ctx context.Context, tenantNamespace string, charts []apiv1alpha1.ODGChart) error {
	desired := make(map[string]bool, len(charts))
	for _, ch := range charts {
		desired[ch.ChartName] = true
	}

	ociList := &sourcev1.OCIRepositoryList{}
	if err := r.PlatformCluster.Client().List(ctx, ociList,
		client.InNamespace(tenantNamespace),
		client.MatchingLabels{managedByLabel: managedByLabelValue},
	); err != nil {
		return fmt.Errorf("failed to list OCIRepositories: %w", err)
	}
	for i := range ociList.Items {
		if !desired[ociList.Items[i].Name] {
			if err := r.PlatformCluster.Client().Delete(ctx, &ociList.Items[i]); client.IgnoreNotFound(err) != nil {
				return fmt.Errorf("failed to delete OCIRepository %q: %w", ociList.Items[i].Name, err)
			}
		}
	}

	hrList := &helmv2.HelmReleaseList{}
	if err := r.PlatformCluster.Client().List(ctx, hrList,
		client.InNamespace(tenantNamespace),
		client.MatchingLabels{managedByLabel: managedByLabelValue},
	); err != nil {
		return fmt.Errorf("failed to list HelmReleases: %w", err)
	}
	for i := range hrList.Items {
		if !desired[hrList.Items[i].Name] {
			if err := r.deleteRemovedChart(ctx, tenantNamespace, hrList.Items[i].Name); err != nil {
				return err
			}
		}
	}

	return nil
}

func (r *ODGReconciler) deleteRemovedChart(ctx context.Context, tenantNamespace, chartName string) error {
	hr := &helmv2.HelmRelease{ObjectMeta: metav1.ObjectMeta{Name: chartName, Namespace: tenantNamespace}}
	if err := r.PlatformCluster.Client().Delete(ctx, hr); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("failed to delete HelmRelease %q: %w", chartName, err)
	}
	secretName := chartName + helmValuesSuffix
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: tenantNamespace}}
	if err := r.PlatformCluster.Client().Delete(ctx, secret); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("failed to delete values secret %q: %w", secretName, err)
	}
	return nil
}

// StableODGNamespace computes the namespace on the workload cluster that belongs to the given ODG.
// onboardingName and onboardingNamespace are name and namespace of the ODG resource on the onboarding cluster.
func StableODGNamespace(onboardingNamespace, onboardingName string) string {
	// Use a tenant agnostic namespace for now (assume each ODG runs in a dedicated cluster)
	// res := controller.NameHashSHAKE128Base32(onboardingNamespace, onboardingName)
	return OdgSystemNamespacePrefix
}

// mergeODGConfiguration fetches the ConfigMap and Secret referenced in the ODG spec,
// parses the "values.yaml" key from each as JSON, and merges them (Secret on top) into base.
func (r *ODGReconciler) mergeODGConfiguration(ctx context.Context, base *apiextensionsv1.JSON, svcobj *apiv1alpha1.ODG) (*apiextensionsv1.JSON, error) {
	result := base

	if ref := svcobj.Spec.ConfigurationRef; ref != nil {
		cm := &corev1.ConfigMap{}
		if err := r.OnboardingCluster.Client().Get(ctx, client.ObjectKey{Name: ref.Name, Namespace: svcobj.Namespace}, cm); err != nil {
			return nil, fmt.Errorf("failed to get ConfigMap %q: %w", ref.Name, err)
		}
		overlay, err := dataToJSON([]byte(cm.Data["values.yaml"]))
		if err != nil {
			return nil, fmt.Errorf("ConfigMap %q values.yaml: %w", ref.Name, err)
		}
		if result, err = mergeHelmValues(result, overlay); err != nil {
			return nil, err
		}
	}

	if ref := svcobj.Spec.SecretsRef; ref != nil {
		secret := &corev1.Secret{}
		if err := r.OnboardingCluster.Client().Get(ctx, client.ObjectKey{Name: ref.Name, Namespace: svcobj.Namespace}, secret); err != nil {
			return nil, fmt.Errorf("failed to get Secret %q: %w", ref.Name, err)
		}
		overlay, err := dataToJSON(secret.Data["values.yaml"])
		if err != nil {
			return nil, fmt.Errorf("secret %q values.yaml: %w", ref.Name, err)
		}
		if result, err = mergeHelmValues(result, overlay); err != nil {
			return nil, err
		}
	}

	return result, nil
}

// dataToJSON converts raw YAML or JSON bytes to canonical JSON for merging.
// Returns nil (not an error) when data is empty.
func dataToJSON(data []byte) (*apiextensionsv1.JSON, error) {
	if len(data) == 0 {
		return nil, nil
	}
	jsonBytes, err := sigsyaml.YAMLToJSON(data)
	if err != nil {
		return nil, fmt.Errorf("yaml to json: %w", err)
	}
	return &apiextensionsv1.JSON{Raw: jsonBytes}, nil
}

// mergeHelmValues performs a deep JSON merge of overlay on top of base.
// Map values are merged recursively; all other types are overwritten by the overlay.
// Returns nil when both inputs are nil.
func mergeHelmValues(base, overlay *apiextensionsv1.JSON) (*apiextensionsv1.JSON, error) {
	if overlay == nil {
		return base, nil
	}
	if base == nil {
		return overlay, nil
	}

	var baseMap, overlayMap map[string]any
	if err := json.Unmarshal(base.Raw, &baseMap); err != nil {
		return nil, fmt.Errorf("unmarshal base helm values: %w", err)
	}
	if err := json.Unmarshal(overlay.Raw, &overlayMap); err != nil {
		return nil, fmt.Errorf("unmarshal overlay helm values: %w", err)
	}

	deepMerge(baseMap, overlayMap)

	raw, err := json.Marshal(baseMap)
	if err != nil {
		return nil, fmt.Errorf("marshal merged helm values: %w", err)
	}
	return &apiextensionsv1.JSON{Raw: raw}, nil
}

// deepMerge merges src into dst in place. Nested maps are merged recursively;
// any other type in src overwrites the value in dst.
func deepMerge(dst, src map[string]any) {
	for k, srcVal := range src {
		dstVal, exists := dst[k]
		if !exists {
			dst[k] = srcVal
			continue
		}
		srcMap, srcIsMap := srcVal.(map[string]any)
		dstMap, dstIsMap := dstVal.(map[string]any)
		if srcIsMap && dstIsMap {
			deepMerge(dstMap, srcMap)
		} else {
			dst[k] = srcVal
		}
	}
}
