/*
** Karpenter Provider OCI
**
** Copyright (c) 2026 Oracle and/or its affiliates.
** Licensed under the Universal Permissive License v 1.0 as shown at https://oss.oracle.com/licenses/upl/
 */

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/user"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/awslabs/operatorpkg/status"
	instancepkg "github.com/oracle/karpenter-provider-oci/pkg/providers/instance"
	"github.com/oracle/karpenter-provider-oci/pkg/providers/instancetype"
	"github.com/oracle/oci-go-sdk/v65/common"
	"github.com/oracle/oci-go-sdk/v65/common/auth"
	ocicore "github.com/oracle/oci-go-sdk/v65/core"
	"github.com/samber/lo"
	appsv1 "k8s.io/api/apps/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ociv1beta1 "github.com/oracle/karpenter-provider-oci/pkg/apis/v1beta1"
	npnv1beta1 "github.com/oracle/karpenter-provider-oci/pkg/npn/apis/v1beta1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	crlog "sigs.k8s.io/controller-runtime/pkg/log"
	autoscalingv1beta1 "sigs.k8s.io/karpenter/pkg/apis/autoscaling/v1beta1"
	karpenterv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	karpenterv1alpha1 "sigs.k8s.io/karpenter/pkg/apis/v1alpha1"
)

func init() {
	crlog.SetLogger(zap.New(zap.UseDevMode(true)))
}

const (
	TestTimeout             = 30 * time.Minute
	PollInterval            = 5 * time.Second
	NodeProvisionTimeout    = 45 * time.Minute
	PodScheduleTimeout      = 2 * time.Minute
	ResourceCreationTimeout = 2 * time.Minute
	NodePoolLabel           = "karpenter.sh/nodepool"
	ReadyConditionType      = "Ready"
	TrueConditionStatus     = "True"
	TrueStr                 = "true"
)

var (
	expectedConditions = ociv1beta1.OCINodeClassStatus{
		Conditions: []status.Condition{
			{
				Type:   "NodeCompartment",
				Status: "True",
				Reason: "NodeCompartment",
			},
			{
				Type:   "Image",
				Status: "True",
				Reason: "Image",
			},
			{
				Type:   "KmsKey",
				Status: "True",
				Reason: "KmsKey",
			},
			{
				Type:   "Network",
				Status: "True",
				Reason: "Network",
			},
			{
				Type:   "Ready",
				Status: "True",
				Reason: "Ready",
			},
		},
	}
)

// LARGE_SHAPE_TEST_ENABLED env var (default "true") gates large/expensive tests globally.
// When set to any non-empty value other than "true", large shape tests are disabled.
var largeShapesEnabled = func() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("LARGE_SHAPE_TEST_ENABLED")))
	return v == "" || v == TrueStr
}()

type capacityReservationExpectedResult struct {
	capacityReservationId   string
	capacityReservationName string
	shape                   string
}

type E2ETestSuite struct {
	ctx                context.Context
	t                  *testing.T
	ctrlClient         client.Client
	testConfig         *KarpenterE2ETestConfig
	computeClient      *ocicore.ComputeClient
	networkClient      *ocicore.VirtualNetworkClient
	blockStorageClient *ocicore.BlockstorageClient
	httpClient         *http.Client
	clusterApiHost     string
}

type secondVnicDetails struct {
	vnicAttachment ocicore.VnicAttachment
	vnic           ocicore.Vnic
}

// createOCINodeClass creates the OCINodeClass
func (s *E2ETestSuite) createOCINodeClass() error {
	nodeClass := oCINodeClass(s.testConfig.OCINodeClass.Name, s.testConfig)
	s.t.Logf("Creating OCINodeClass %s", nodeClass.Name)
	return s.ctrlClient.Create(s.ctx, nodeClass)
}

// createNodePool creates the NodePool
func (s *E2ETestSuite) createNodePool() error {
	nodePool := karpenterNodePool(s.testConfig.NodePool.Name, s.testConfig.OCINodeClass.Name, s.testConfig)
	s.t.Logf("Creating NodePool %s", nodePool.Name)
	return s.ctrlClient.Create(s.ctx, nodePool)
}

func (s *E2ETestSuite) createNodeOverlay() error {
	overlay := nodeOverlay(s.testConfig)
	s.t.Logf("Creating NodeOverlay %s", overlay.Name)
	return s.ctrlClient.Create(s.ctx, overlay)
}

func (s *E2ETestSuite) deleteNodeOverlay() error {
	s.t.Logf("Deleting NodeOverlay %s", s.testConfig.NodeOverlayTest.Name)
	return s.deleteClusterScopedByName(s.testConfig.NodeOverlayTest.Name, func() client.Object {
		return &karpenterv1alpha1.NodeOverlay{}
	})
}

// deleteOCINodeClass removes the OCINodeClass.
func (s *E2ETestSuite) deleteOCINodeClass() error {
	s.t.Logf("Deleting OCINodeClass %s", s.testConfig.OCINodeClass.Name)
	return s.deleteClusterScopedByName(s.testConfig.OCINodeClass.Name, func() client.Object {
		return &ociv1beta1.OCINodeClass{}
	})
}

// deleteClusterScopedByName deletes a cluster-scoped object by name.
func (s *E2ETestSuite) deleteClusterScopedByName(name string, factory func() client.Object) error {
	obj := factory()
	if err := s.ctrlClient.Get(s.ctx, client.ObjectKey{Name: name}, obj); err != nil {
		return err
	}
	if err := s.ctrlClient.Delete(s.ctx, obj); err != nil {
		return err
	}
	require.Eventually(s.t, func() bool {
		check := factory()
		err := s.ctrlClient.Get(s.ctx, client.ObjectKey{Name: name}, check)
		return apierrors.IsNotFound(err)
	}, ResourceCreationTimeout, PollInterval, "%s should be deleted", name)
	return nil
}

// deleteNodePool removes the NodePool.
func (s *E2ETestSuite) deleteNodePool() error {
	s.t.Logf("Deleting NodePool %s", s.testConfig.NodePool.Name)
	return s.deleteClusterScopedByName(s.testConfig.NodePool.Name, func() client.Object { return &karpenterv1.NodePool{} })
}

func (s *E2ETestSuite) deleteDeployment() error {
	deployment := &appsv1.Deployment{}
	if err := s.ctrlClient.Get(s.ctx, client.ObjectKey{Name: s.testConfig.TestDeployment.Name,
		Namespace: s.testConfig.Namespace}, deployment); err != nil {
		return err
	}
	s.t.Logf("Deleting Deployment %s in namespace %s", deployment.Name, s.testConfig.Namespace)
	if err := s.ctrlClient.Delete(s.ctx, deployment); err != nil {
		return err
	}
	require.Eventually(s.t, func() bool {
		err := s.ctrlClient.Get(s.ctx, client.ObjectKey{Name: s.testConfig.TestDeployment.Name,
			Namespace: s.testConfig.Namespace}, &appsv1.Deployment{})
		return apierrors.IsNotFound(err)
	}, ResourceCreationTimeout, PollInterval, "Deployment should be deleted before proceeding: %s",
		s.testConfig.TestDeployment.Name)
	return nil
}

// Deletes in reverse, validates non-existence
func (s *E2ETestSuite) teardown() {
	if s.testConfig.CapacityBufferTest.Name != "" {
		if err := s.deleteCapacityBuffer(); err != nil && !apierrors.IsNotFound(err) {
			s.t.Logf("Error deleting CapacityBuffer: %v", err)
		}
	}

	if err := s.deleteDeployment(); err != nil && !apierrors.IsNotFound(err) {
		s.t.Logf("Error deleting Deployment: %v", err)
	}

	s.ensureAllNodeClaimDeleted()

	if s.testConfig.NodeOverlayTest.Name != "" {
		if err := s.deleteNodeOverlay(); err != nil && !apierrors.IsNotFound(err) {
			s.t.Logf("Error deleting NodeOverlay: %v", err)
		}
	}

	if s.testConfig.StaticCapacityTest.NodePoolName != "" {
		if err := s.deleteClusterScopedByName(s.testConfig.StaticCapacityTest.NodePoolName, func() client.Object {
			return &karpenterv1.NodePool{}
		}); err != nil && !apierrors.IsNotFound(err) {
			s.t.Logf("Error deleting static NodePool: %v", err)
		}
	}

	if err := s.deleteNodePool(); err != nil && !apierrors.IsNotFound(err) {
		s.t.Logf("Error deleting NodePool: %v", err)
	}

	if err := s.deleteOCINodeClass(); err != nil && !apierrors.IsNotFound(err) {
		s.t.Logf("Error deleting OCINodeClass: %v", err)
	}
}

func (s *E2ETestSuite) ensureAllNodeClaimDeleted() {
	labels := client.MatchingLabels(map[string]string{NodePoolLabel: s.testConfig.NodePool.Name})
	require.Eventually(s.t, func() bool {
		var nodeClaimList karpenterv1.NodeClaimList
		err := s.ctrlClient.List(s.ctx, &nodeClaimList, labels)
		return err == nil && len(nodeClaimList.Items) == 0
	}, TestTimeout, PollInterval, "All NodeClaims should be deleted")
}

func (s *E2ETestSuite) setup() {
	// Pre-clean any existing resources from previous runs (delete only if they exist)
	if s.testConfig.CapacityBufferTest.Name != "" {
		if err := s.deleteCapacityBuffer(); err != nil && !apierrors.IsNotFound(err) {
			s.t.Logf("Warning: failed to delete existing CapacityBuffer: %v", err)
		}
	}

	if err := s.deleteDeployment(); err != nil && !apierrors.IsNotFound(err) {
		s.t.Logf("Warning: failed to delete existing test Deployment: %v", err)
	}

	if s.testConfig.NodeOverlayTest.Name != "" {
		if err := s.deleteNodeOverlay(); err != nil && !apierrors.IsNotFound(err) {
			s.t.Logf("Warning: failed to delete existing NodeOverlay: %v", err)
		}
	}

	if s.testConfig.StaticCapacityTest.NodePoolName != "" {
		if err := s.deleteClusterScopedByName(s.testConfig.StaticCapacityTest.NodePoolName, func() client.Object {
			return &karpenterv1.NodePool{}
		}); err != nil && !apierrors.IsNotFound(err) {
			s.t.Logf("Warning: failed to delete existing static NodePool: %v", err)
		}
	}

	// Ensure all NodeClaims for the test NodePool are deleted before proceeding
	s.ensureAllNodeClaimDeleted()

	// Delete NodePool if it exists
	if err := s.deleteNodePool(); err != nil && !apierrors.IsNotFound(err) {
		s.t.Logf("Warning: failed to delete existing NodePool: %v", err)
	}

	// Delete OCINodeClass if it exists
	if err := s.deleteOCINodeClass(); err != nil && !apierrors.IsNotFound(err) {
		s.t.Logf("Warning: failed to delete existing OCINodeClass: %v", err)
	}

	// Create fresh resources
	require.NoError(s.t, s.createOCINodeClass(), "failed to create OCINodeClass")
	require.NoError(s.t, s.createNodePool(), "failed to create NodePool")
	deployment := testDeployment(s.testConfig)
	require.NoError(s.t, s.ctrlClient.Create(s.ctx, deployment), "failed to create test deployment")
}

// NewE2ETestSuite creates a new test suite instance for OCI
func TestKarpenterE2EFlannel(t *testing.T) {
	s, done := createE2ETest(t, "KUBECONFIG", "testdata/e2e_test_config_flannel.json")
	if done {
		return
	}
	skipCleanup := strings.ToLower(strings.TrimSpace(os.Getenv("SKIP_CLEANUP"))) == TrueStr
	if skipCleanup {
		t.Log("SKIP_CLEANUP=true; skipping teardown")
	} else {
		defer s.teardown()
	}
	s.setup()

	t.Run("EndToEndFlow", func(t *testing.T) {
		s.TestScaleUp()
		s.TestPlatformConfig()
		s.TestSchedulingLabels()
		s.TestShapeConfig()
		s.TestAgentConfig()
		s.TestCapacityReservation()
		s.TestCapacityReservationFull()
		s.TestDriftDetection()
		s.TestCostBasedConsolidation()
		// compute clusters are immutable, so have the test at last
		if largeShapesEnabled {
			s.TestComputeCluster()
		} else {
			t.Log("Skipping compute cluster test because LARGE_SHAPE_TEST_ENABLED != true")
		}
		s.TestScaleDown()
	})
}

// TestKarpenterE2ECapacityReservationFull runs TestCapacityReservationFull on its own against the
// cluster in KUBECONFIG, without the shared suite setup. CapacityReservationFullTest.NodeClassToCopy
// must name an OCINodeClass that already exists there.
func TestKarpenterE2ECapacityReservationFull(t *testing.T) {
	s, done := createE2ETest(t, "KUBECONFIG", "testdata/e2e_test_config_flannel.json")
	if done {
		return
	}
	s.TestCapacityReservationFull()
}

func TestKarpenterE2ENpn(t *testing.T) {
	s, done := createE2ETest(t, "KUBECONFIG_NPN", "testdata/e2e_test_config_npn.json")
	if done {
		return
	}
	skipCleanup := strings.ToLower(strings.TrimSpace(os.Getenv("SKIP_CLEANUP"))) == TrueStr
	if skipCleanup {
		t.Log("SKIP_CLEANUP=true; skipping teardown")
	} else {
		defer s.teardown()
	}
	s.setup()

	t.Run("EndToEndFlow", func(t *testing.T) {
		s.TestScaleUp()
		s.TestNodeOverlay()
		s.TestNpnDriftDetection()
		s.TestFlexShapeMultipleVnics()
		s.TestScaleDown()
		s.TestCapacityBuffer()
		s.TestStaticCapacity()
	})
}

func getOciConfigProvider(e2eTestConfig *KarpenterE2ETestConfig) (common.ConfigurationProvider, error) {
	switch e2eTestConfig.OciAuthMethodForTest {
	case "INSTANCE_PRINCIPAL":
		return auth.InstancePrincipalConfigurationProvider()
	default:
		u, err := user.Current()
		if err != nil {
			fmt.Printf("Error in finding user.")
			return nil, err
		}

		return common.CustomProfileSessionTokenConfigProvider(fmt.Sprintf("%s/.oci/config", u.HomeDir),
			e2eTestConfig.OciProfile), nil
	}
}

func createE2ETest(t *testing.T, kubeConfigEnvVar string, testConfigFile string) (*E2ETestSuite, bool) {
	ctx := context.Background()

	scheme := runtime.NewScheme()
	_ = ociv1beta1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = appsv1.AddToScheme(scheme)
	_ = rbacv1.AddToScheme(scheme)
	_ = policyv1.AddToScheme(scheme)
	_ = apiextensionsv1.AddToScheme(scheme)
	_ = npnv1beta1.AddToScheme(scheme)
	gv := schema.GroupVersion{Group: "karpenter.sh", Version: "v1"}
	metav1.AddToGroupVersion(scheme, gv)
	scheme.AddKnownTypes(gv,
		&karpenterv1.NodePool{},
		&karpenterv1.NodePoolList{},
		&karpenterv1.NodeClaim{},
		&karpenterv1.NodeClaimList{},
	)
	gvAlpha := schema.GroupVersion{Group: "karpenter.sh", Version: "v1alpha1"}
	metav1.AddToGroupVersion(scheme, gvAlpha)
	scheme.AddKnownTypes(gvAlpha,
		&karpenterv1alpha1.NodeOverlay{},
		&karpenterv1alpha1.NodeOverlayList{},
	)
	gvCapacityBuffer := schema.GroupVersion{Group: autoscalingv1beta1.Group, Version: "v1beta1"}
	metav1.AddToGroupVersion(scheme, gvCapacityBuffer)
	scheme.AddKnownTypes(gvCapacityBuffer,
		&autoscalingv1beta1.CapacityBuffer{},
		&autoscalingv1beta1.CapacityBufferList{},
	)

	// Initialize Kubernetes client
	config, err := rest.InClusterConfig()
	if err != nil {
		// Fallback to local kubeconfig for development
		loadingRules := &clientcmd.ClientConfigLoadingRules{
			ExplicitPath: os.Getenv(kubeConfigEnvVar),
		}
		configOverrides := &clientcmd.ConfigOverrides{ClusterInfo: api.Cluster{}}
		kubeConfig := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
			loadingRules,
			configOverrides,
		)
		config, err = kubeConfig.ClientConfig()
		require.NoError(t, err, "Failed to create Kubernetes config from kubeconfig")
	}

	// Initialize controller-runtime client
	ctrlClient, err := client.New(config, client.Options{Scheme: scheme})
	require.NoError(t, err, "Failed to create controller-runtime client")

	e2eTestConfig, err := loadE2ETestConfig(testConfigFile)
	if err != nil {
		fmt.Printf("Error loading config: %v\n", err)
		return nil, true
	}

	configProvider, err := getOciConfigProvider(e2eTestConfig)
	require.NoError(t, err, "Failed to create config provider for OCI auth method")

	computeClient, err := ocicore.NewComputeClientWithConfigurationProvider(configProvider)
	require.NoError(t, err, "Failed to create ComputeClient with OCI session auth")
	netWorkClient, err := ocicore.NewVirtualNetworkClientWithConfigurationProvider(configProvider)
	require.NoError(t, err, "Failed to create VCN client with OCI session auth")
	blockStorageClient, err := ocicore.NewBlockstorageClientWithConfigurationProvider(configProvider)
	require.NoError(t, err, "Failed to create block storage client with OCI session auth")
	rawHttpClient, err := rest.HTTPClientFor(config)
	require.NoError(t, err, "Failed to create kube http client")

	s := &E2ETestSuite{
		ctx:                ctx,
		t:                  t,
		ctrlClient:         ctrlClient,
		testConfig:         e2eTestConfig,
		computeClient:      &computeClient,
		networkClient:      &netWorkClient,
		blockStorageClient: &blockStorageClient,
		httpClient:         rawHttpClient,
		clusterApiHost:     config.Host,
	}
	return s, false
}

func (s *E2ETestSuite) TestScaleUp() {
	s.t.Run("ScaleUp", func(t *testing.T) {
		t.Log("Start Scaleup testing")
		s.ensureDeploymentReplicas(s.testConfig.TestDeployment.Name, s.testConfig.Namespace,
			s.testConfig.TestDeployment.Replicas)

		err := s.waitAndVerifyNodes(s.verifyScaleup, "")
		require.NoError(t, err, "Node don't came up correctly for scaleup test")
		testConfig := s.testConfig.OCINodeClass
		s.verifyNodeClaim(s.testConfig.NodePool.Name, karpenterv1.CapacityTypeOnDemand, testConfig.ImageId)
		err = s.checkPodsReady(s.testConfig.TestDeployment.Name, int(s.testConfig.TestDeployment.Replicas))
		require.NoError(t, err, "All pods should be running after scaleup test")
		nodeClass, err := s.GetOciNodeClass(s.testConfig.OCINodeClass.Name)
		require.NoError(t, err, "should be able to get nodeclass")
		s.verifyOciNodeClassStatusConditions(nodeClass, expectedConditions)
		s.verifyOciNodeClassStatusNetwork(nodeClass, testConfig.NsgName, testConfig.Nsgs[0],
			testConfig.SubnetName, testConfig.SubnetID)
		s.verifyOciNodeClassStatusVolume(nodeClass, testConfig.KmsKey, testConfig.KmsKeyName)

		t.Log("Scaleup test successful")
	})
}

func (s *E2ETestSuite) TestNodeOverlay() {
	s.t.Run("NodeOverlay", func(t *testing.T) {
		t.Log("Start NodeOverlay testing")
		t.Logf("NodeOverlay config: name=%s candidateShapes=%v preferredShape=%s priceAdjustment=%s",
			s.testConfig.NodeOverlayTest.Name,
			s.testConfig.NodeOverlayTest.CandidateShapes,
			s.testConfig.NodeOverlayTest.PreferredShape,
			s.testConfig.NodeOverlayTest.PriceAdjustment)

		mainNodePool := &karpenterv1.NodePool{}
		require.NoError(t, s.ctrlClient.Get(s.ctx, client.ObjectKey{Name: s.testConfig.NodePool.Name}, mainNodePool),
			"should be able to get main nodepool")
		originalRequirements := append([]karpenterv1.NodeSelectorRequirementWithMinValues(nil),
			mainNodePool.Spec.Template.Spec.Requirements...)
		originalConsolidateAfter := mainNodePool.Spec.Disruption.ConsolidateAfter

		t.Log("Scaling workload down and deleting existing NodeClaims before applying NodeOverlay")
		s.ensureDeploymentReplicas(s.testConfig.TestDeployment.Name, s.testConfig.Namespace, 0)
		s.ensureAllNodeClaimDeleted()

		t.Logf("Patching NodePool %s requirements to candidate shapes %v",
			s.testConfig.NodePool.Name, s.testConfig.NodeOverlayTest.CandidateShapes)
		require.NoError(t, s.PatchNodePoolRequirements(
			mainNodePool,
			[]string{corev1.LabelInstanceTypeStable, ociv1beta1.OciInstanceShape},
			map[string][]string{ociv1beta1.OciInstanceShape: s.testConfig.NodeOverlayTest.CandidateShapes},
		), "failed to patch nodepool for nodeoverlay test")

		t.Cleanup(func() {
			require.NoError(t, s.ctrlClient.Get(s.ctx, client.ObjectKey{Name: s.testConfig.NodePool.Name}, mainNodePool))
			patched := mainNodePool.DeepCopy()
			patched.Spec.Disruption.ConsolidateAfter = originalConsolidateAfter
			patched.Spec.Template.Spec.Requirements = originalRequirements
			require.NoError(t, s.ctrlClient.Patch(s.ctx, patched, client.MergeFrom(mainNodePool)),
				"failed to restore nodepool settings")
		})
		// Consolidation could otherwise replace an incorrect initial launch and mask the failure.
		require.NoError(t, s.ctrlClient.Get(s.ctx, client.ObjectKey{Name: s.testConfig.NodePool.Name}, mainNodePool))
		patched := mainNodePool.DeepCopy()
		patched.Spec.Disruption.ConsolidateAfter = karpenterv1.NillableDuration{}
		require.NoError(t, s.ctrlClient.Patch(s.ctx, patched, client.MergeFrom(mainNodePool)),
			"failed to disable consolidation for nodeoverlay test")

		t.Logf("Creating NodeOverlay %s and waiting for Ready", s.testConfig.NodeOverlayTest.Name)
		require.NoError(t, s.createNodeOverlay(), "failed to create nodeoverlay")
		require.NoError(t, wait.PollUntilContextTimeout(s.ctx, PollInterval, ResourceCreationTimeout, true,
			func(context.Context) (bool, error) {
				overlay := &karpenterv1alpha1.NodeOverlay{}
				if err := s.ctrlClient.Get(s.ctx, client.ObjectKey{Name: s.testConfig.NodeOverlayTest.Name}, overlay); err != nil {
					return false, err
				}
				readyCond, found := lo.Find(overlay.Status.Conditions, func(c status.Condition) bool {
					return c.Type == ReadyConditionType
				})
				if !found {
					s.t.Logf("NodeOverlay %s has no Ready condition yet", overlay.Name)
					return false, nil
				}
				if readyCond.ObservedGeneration != overlay.Generation {
					s.t.Logf("NodeOverlay %s Ready condition observedGeneration=%d generation=%d",
						overlay.Name, readyCond.ObservedGeneration, overlay.Generation)
					return false, nil
				}
				if string(readyCond.Status) != TrueConditionStatus {
					s.t.Logf("NodeOverlay %s Ready status=%s", overlay.Name, readyCond.Status)
					return false, nil
				}
				return true, nil
			}), "nodeoverlay should become ready")

		t.Logf("Scaling workload back up and validating preferred shape %s",
			s.testConfig.NodeOverlayTest.PreferredShape)
		s.ensureDeploymentReplicas(s.testConfig.TestDeployment.Name, s.testConfig.Namespace,
			s.testConfig.TestDeployment.Replicas)
		require.NoError(t, s.waitAndVerifyNodes(s.verifyInstanceShape, s.testConfig.NodeOverlayTest.PreferredShape),
			"nodeoverlay should steer provisioning to the preferred shape")
		s.verifyNodeClaim(s.testConfig.NodePool.Name, karpenterv1.CapacityTypeOnDemand, s.testConfig.OCINodeClass.ImageId)
		require.NoError(t, s.checkPodsReady(s.testConfig.TestDeployment.Name, int(s.testConfig.TestDeployment.Replicas)),
			"all pods should be running after nodeoverlay test")

		require.NoError(t, s.ctrlClient.Get(s.ctx, client.ObjectKey{Name: s.testConfig.NodePool.Name}, mainNodePool))
		patched = mainNodePool.DeepCopy()
		patched.Spec.Disruption.ConsolidateAfter = originalConsolidateAfter
		require.NoError(t, s.ctrlClient.Patch(s.ctx, patched, client.MergeFrom(mainNodePool)),
			"failed to restore consolidation before nodeoverlay cleanup")
		t.Log("Scaling workload down and removing NodeOverlay before restoring NodePool requirements")
		s.ensureDeploymentReplicas(s.testConfig.TestDeployment.Name, s.testConfig.Namespace, 0)
		s.ensureAllNodeClaimDeleted()
		require.NoError(t, s.deleteNodeOverlay(), "failed to delete nodeoverlay")

		t.Logf("Restoring original requirements on NodePool %s", s.testConfig.NodePool.Name)
		require.NoError(t, s.ctrlClient.Get(s.ctx, client.ObjectKey{Name: s.testConfig.NodePool.Name}, mainNodePool),
			"should be able to get nodepool for restore")
		patched = mainNodePool.DeepCopy()
		patched.Spec.Template.Spec.Requirements = originalRequirements
		require.NoError(t, s.ctrlClient.Patch(s.ctx, patched, client.MergeFrom(mainNodePool)),
			"failed to restore nodepool requirements")

		t.Log("Scaling workload back up and validating baseline provisioning after cleanup")
		s.ensureDeploymentReplicas(s.testConfig.TestDeployment.Name, s.testConfig.Namespace,
			s.testConfig.TestDeployment.Replicas)
		require.NoError(t, s.waitAndVerifyNodes(s.verifyScaleup, ""),
			"nodepool should return to baseline provisioning after nodeoverlay cleanup")
		s.verifyNodeClaim(s.testConfig.NodePool.Name, karpenterv1.CapacityTypeOnDemand, s.testConfig.OCINodeClass.ImageId)
		require.NoError(t, s.checkPodsReady(s.testConfig.TestDeployment.Name, int(s.testConfig.TestDeployment.Replicas)),
			"all pods should be running after restoring nodepool requirements")
		t.Log("NodeOverlay test successful")
	})
}

func capacityBuffer(config *KarpenterE2ETestConfig) *autoscalingv1beta1.CapacityBuffer {
	strategy := autoscalingv1beta1.ActiveProvisioningStrategy
	replicas := config.CapacityBufferTest.BufferReplicas
	return &autoscalingv1beta1.CapacityBuffer{
		ObjectMeta: metav1.ObjectMeta{
			Name:      config.CapacityBufferTest.Name,
			Namespace: config.Namespace,
		},
		Spec: autoscalingv1beta1.CapacityBufferSpec{
			ProvisioningStrategy: &strategy,
			ScalableRef: &autoscalingv1beta1.ScalableRef{
				APIGroup: "apps",
				Kind:     "Deployment",
				Name:     config.TestDeployment.Name,
			},
			Replicas: &replicas,
		},
	}
}

func (s *E2ETestSuite) createCapacityBuffer() error {
	buffer := capacityBuffer(s.testConfig)
	s.t.Logf("Creating CapacityBuffer %s/%s", buffer.Namespace, buffer.Name)
	return s.ctrlClient.Create(s.ctx, buffer)
}

func (s *E2ETestSuite) deleteCapacityBuffer() error {
	key := client.ObjectKey{
		Name:      s.testConfig.CapacityBufferTest.Name,
		Namespace: s.testConfig.Namespace,
	}
	buffer := &autoscalingv1beta1.CapacityBuffer{}
	if err := s.ctrlClient.Get(s.ctx, key, buffer); err != nil {
		return err
	}

	s.t.Logf("Deleting CapacityBuffer %s/%s", key.Namespace, key.Name)
	if err := s.ctrlClient.Delete(s.ctx, buffer); err != nil {
		return err
	}
	return wait.PollUntilContextTimeout(s.ctx, PollInterval, ResourceCreationTimeout, true,
		func(context.Context) (bool, error) {
			err := s.ctrlClient.Get(s.ctx, key, &autoscalingv1beta1.CapacityBuffer{})
			return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
		})
}

func (s *E2ETestSuite) scaleTestDeployment(replicas int32) error {
	deployment := &appsv1.Deployment{}
	key := client.ObjectKey{Name: s.testConfig.TestDeployment.Name, Namespace: s.testConfig.Namespace}
	if err := s.ctrlClient.Get(s.ctx, key, deployment); err != nil {
		return err
	}
	if deployment.Spec.Replicas != nil && *deployment.Spec.Replicas == replicas {
		return nil
	}
	deployment.Spec.Replicas = &replicas
	return s.ctrlClient.Update(s.ctx, deployment)
}

func (s *E2ETestSuite) waitForCapacityBufferCondition(
	conditionType string,
	expectedStatus metav1.ConditionStatus,
	transitionedAfter time.Time,
) (*metav1.Condition, error) {
	key := client.ObjectKey{
		Name:      s.testConfig.CapacityBufferTest.Name,
		Namespace: s.testConfig.Namespace,
	}
	var matched metav1.Condition
	err := wait.PollUntilContextTimeout(s.ctx, PollInterval, NodeProvisionTimeout, true,
		func(context.Context) (bool, error) {
			buffer := &autoscalingv1beta1.CapacityBuffer{}
			if err := s.ctrlClient.Get(s.ctx, key, buffer); err != nil {
				return false, err
			}
			for _, condition := range buffer.Status.Conditions {
				if condition.Type != conditionType {
					continue
				}
				s.t.Logf("CapacityBuffer %s condition=%s status=%s reason=%s message=%q",
					buffer.Name, condition.Type, condition.Status, condition.Reason, condition.Message)
				if condition.ObservedGeneration != buffer.Generation || condition.Status != expectedStatus {
					return false, nil
				}
				if !transitionedAfter.IsZero() && !condition.LastTransitionTime.Time.After(transitionedAfter) {
					return false, nil
				}
				matched = condition
				return true, nil
			}
			return false, nil
		})
	if err != nil {
		return nil, err
	}
	return &matched, nil
}

func (s *E2ETestSuite) waitForCapacityBufferReplicas(replicas int32) error {
	key := client.ObjectKey{
		Name:      s.testConfig.CapacityBufferTest.Name,
		Namespace: s.testConfig.Namespace,
	}
	return wait.PollUntilContextTimeout(s.ctx, PollInterval, ResourceCreationTimeout, true,
		func(context.Context) (bool, error) {
			buffer := &autoscalingv1beta1.CapacityBuffer{}
			if err := s.ctrlClient.Get(s.ctx, key, buffer); err != nil {
				return false, err
			}
			return buffer.Status.Replicas != nil && *buffer.Status.Replicas == replicas, nil
		})
}

func (s *E2ETestSuite) waitForReadyNodeCountGreaterThan(count int) (int, error) {
	readyNodeCount := 0
	err := wait.PollUntilContextTimeout(s.ctx, PollInterval, NodeProvisionTimeout, true,
		func(context.Context) (bool, error) {
			nodes, err := s.getReadyNodes(client.MatchingLabels{NodePoolLabel: s.testConfig.NodePool.Name})
			if err != nil {
				return false, err
			}
			readyNodeCount = len(nodes)
			return readyNodeCount > count, nil
		})
	return readyNodeCount, err
}

func (s *E2ETestSuite) waitForNoTestNodeClaims() error {
	return wait.PollUntilContextTimeout(s.ctx, PollInterval, TestTimeout, true,
		func(context.Context) (bool, error) {
			claims := &karpenterv1.NodeClaimList{}
			if err := s.ctrlClient.List(s.ctx, claims,
				client.MatchingLabels{NodePoolLabel: s.testConfig.NodePool.Name}); err != nil {
				return false, err
			}
			return len(claims.Items) == 0, nil
		})
}

func (s *E2ETestSuite) restoreNodePoolRequirements(
	requirements []karpenterv1.NodeSelectorRequirementWithMinValues,
) error {
	nodePool := &karpenterv1.NodePool{}
	if err := s.ctrlClient.Get(s.ctx, client.ObjectKey{Name: s.testConfig.NodePool.Name}, nodePool); err != nil {
		return err
	}
	nodePool.Spec.Template.Spec.Requirements = requirements
	return s.ctrlClient.Update(s.ctx, nodePool)
}

func (s *E2ETestSuite) TestCapacityBuffer() {
	s.t.Run("CapacityBuffer", func(t *testing.T) {
		config := s.testConfig.CapacityBufferTest
		if config.Name == "" {
			t.Skip("CapacityBuffer test configuration is not set")
		}

		t.Logf("Start CapacityBuffer testing: name=%s instanceType=%s bufferReplicas=%d workloadReplicas=%d",
			config.Name, config.InstanceType, config.BufferReplicas, config.WorkloadReplicas)
		require.NotEmpty(t, config.InstanceType, "instance type must be set")
		require.Positive(t, config.BufferReplicas, "buffer replicas must be positive")
		require.Positive(t, config.WorkloadReplicas, "workload replicas must be positive")

		cleanupComplete := false
		var originalRequirements []karpenterv1.NodeSelectorRequirementWithMinValues
		t.Cleanup(func() {
			if cleanupComplete {
				return
			}
			if err := s.scaleTestDeployment(0); err != nil && !apierrors.IsNotFound(err) {
				t.Logf("Warning: failed to scale test deployment down during CapacityBuffer cleanup: %v", err)
			}
			if err := s.deleteCapacityBuffer(); err != nil && !apierrors.IsNotFound(err) {
				t.Logf("Warning: failed to delete CapacityBuffer during cleanup: %v", err)
			}
			if err := s.waitForNoTestNodeClaims(); err != nil {
				t.Logf("Warning: NodeClaims remained after CapacityBuffer cleanup: %v", err)
			}
			if originalRequirements != nil {
				if err := s.restoreNodePoolRequirements(originalRequirements); err != nil {
					t.Logf("Warning: failed to restore NodePool requirements after CapacityBuffer cleanup: %v", err)
				}
			}
		})

		require.NoError(t, s.scaleTestDeployment(0), "failed to scale the test deployment down")
		require.NoError(t, s.waitForNoTestNodeClaims(), "test NodeClaims should be absent before creating the buffer")

		nodePool := &karpenterv1.NodePool{}
		require.NoError(t, s.ctrlClient.Get(s.ctx, client.ObjectKey{Name: s.testConfig.NodePool.Name}, nodePool),
			"failed to get NodePool for CapacityBuffer test")
		originalRequirements = append(
			[]karpenterv1.NodeSelectorRequirementWithMinValues(nil), nodePool.Spec.Template.Spec.Requirements...)
		require.NoError(t, s.PatchNodePoolRequirements(
			nodePool,
			[]string{corev1.LabelInstanceTypeStable, ociv1beta1.OciInstanceShape},
			map[string][]string{corev1.LabelInstanceTypeStable: {config.InstanceType}},
		), "failed to constrain the CapacityBuffer test to %s", config.InstanceType)

		require.NoError(t, s.createCapacityBuffer(), "failed to create CapacityBuffer")

		_, err := s.waitForCapacityBufferCondition(
			autoscalingv1beta1.ReadyForProvisioningCondition, metav1.ConditionTrue, time.Time{})
		require.NoError(t, err, "CapacityBuffer should become ready for provisioning")
		require.NoError(t, s.waitForCapacityBufferReplicas(config.BufferReplicas),
			"CapacityBuffer should resolve the requested buffer replicas")

		initialNodeCount, err := s.waitForReadyNodeCountGreaterThan(0)
		require.NoError(t, err, "CapacityBuffer should proactively launch a KPO node")
		initialProvisioning, err := s.waitForCapacityBufferCondition(
			autoscalingv1beta1.ProvisioningCondition, metav1.ConditionTrue, time.Time{})
		require.NoError(t, err, "CapacityBuffer should report that its initial capacity is provisioned")
		require.Equal(t, "FitsExistingCapacity", initialProvisioning.Reason,
			"initial buffer capacity should fit on the provisioned KPO node")
		t.Logf("CapacityBuffer provisioned %d initial ready KPO node(s)", initialNodeCount)

		require.NoError(t, s.scaleTestDeployment(config.WorkloadReplicas), "failed to consume buffered capacity")
		refillPending, err := s.waitForCapacityBufferCondition(
			autoscalingv1beta1.ProvisioningCondition,
			metav1.ConditionFalse,
			initialProvisioning.LastTransitionTime.Time,
		)
		require.NoError(t, err, "CapacityBuffer should report that refill capacity is required")
		require.Equal(t, "RequiresNewCapacity", refillPending.Reason,
			"consuming the buffer should require new capacity")
		refilledNodeCount, err := s.waitForReadyNodeCountGreaterThan(initialNodeCount)
		require.NoError(t, err, "Karpenter should launch another node to refill consumed buffer capacity")
		require.NoError(t, s.checkPodsReady(s.testConfig.TestDeployment.Name, int(config.WorkloadReplicas)),
			"all workload pods should be running after consuming buffered capacity")
		refilledProvisioning, err := s.waitForCapacityBufferCondition(
			autoscalingv1beta1.ProvisioningCondition,
			metav1.ConditionTrue,
			refillPending.LastTransitionTime.Time,
		)
		require.NoError(t, err, "CapacityBuffer should return to Provisioning=True after refill")
		require.Equal(t, "FitsExistingCapacity", refilledProvisioning.Reason,
			"the replenished buffer should fit on the ready KPO nodes")
		t.Logf("CapacityBuffer refill successful: ready KPO nodes increased from %d to %d",
			initialNodeCount, refilledNodeCount)

		require.NoError(t, s.scaleTestDeployment(0), "failed to scale workload down after CapacityBuffer test")
		require.NoError(t, s.deleteCapacityBuffer(), "failed to delete CapacityBuffer")
		require.NoError(t, s.waitForNoTestNodeClaims(), "KPO nodes should terminate after deleting the CapacityBuffer")
		require.NoError(t, s.restoreNodePoolRequirements(originalRequirements),
			"failed to restore NodePool requirements after CapacityBuffer test")
		cleanupComplete = true
		t.Log("CapacityBuffer test successful")
	})
}

func (s *E2ETestSuite) TestSchedulingLabels() {
	s.t.Log("Start SchedulingLabels testing")
	s.ensureDeploymentReplicas(s.testConfig.TestDeployment.Name, s.testConfig.Namespace,
		s.testConfig.TestDeployment.Replicas)

	flexShapeDeleteKey := ociv1beta1.OciDenseIoShape
	// LARGE_SHAPE_TEST_ENABLED env var (default "true") gates gpu-shape, baremetal-shape, and denseio-shape together
	if !largeShapesEnabled {
		// If large shapes are disabled, previous case is "instance-shape"; remove it before adding "flex-shape"
		flexShapeDeleteKey = ociv1beta1.OciInstanceShape
	}
	cases := []struct {
		name       string
		deleteKey  string
		addKey     string
		addValue   string
		verifyFunc func(*corev1.Node, any) bool
		expected   any
	}{
		{"cpu-manufacturer-amd", corev1.LabelInstanceTypeStable, ociv1beta1.OciInstanceCPUManufacturer,
			"amd", s.verifyInstanceCPUManufacturer, "amd"},
		{"cpu-manufacturer-intel-drift", ociv1beta1.OciInstanceCPUManufacturer, ociv1beta1.OciInstanceCPUManufacturer,
			"intel", s.verifyInstanceCPUManufacturer, "intel"},
		{"instance-shape", ociv1beta1.OciInstanceCPUManufacturer, ociv1beta1.OciInstanceShape,
			"VM.Standard.E3.Flex", s.verifyInstanceShape, "VM.Standard.E3.Flex"},
		{"gpu-shape", ociv1beta1.OciInstanceShape, ociv1beta1.OciGpuShape, TrueStr,
			s.verifyGPUShape, ""},
		{"baremetal-shape", ociv1beta1.OciGpuShape, ociv1beta1.OciBmShape, TrueStr, s.verifyBareMetalShape, ""},
		{"denseio-shape", ociv1beta1.OciBmShape, ociv1beta1.OciDenseIoShape, TrueStr, s.verifyDenseIOShape, ""},
		{"flex-shape", flexShapeDeleteKey, ociv1beta1.OciFlexShape, TrueStr, s.verifyFlexShape, ""},
	}

	for _, tc := range cases {
		s.t.Run(tc.name, func(t *testing.T) {
			// Skip shape tests when feature flags are disabled
			if !largeShapesEnabled && (tc.name == "gpu-shape" || tc.name == "baremetal-shape" || tc.name == "denseio-shape") {
				t.Skip("Skipping large shape tests because LARGE_SHAPE_TEST_ENABLED != true")
			}
			// 1. patch NodePool to add requirement for addKey=addValue and remove deleteKey
			nodePool := &karpenterv1.NodePool{}
			require.NoError(t, s.ctrlClient.Get(s.ctx, client.ObjectKey{Name: s.testConfig.NodePool.Name}, nodePool))

			require.NoError(t, s.PatchNodePoolRequirements(
				nodePool,
				[]string{tc.deleteKey},
				map[string][]string{tc.addKey: {tc.addValue}},
			), "nodepool should be patched successfully")

			// 2. wait for nodes with the required label to be ready and verify they are correct
			s.t.Logf("Waiting for nodes with %s=%s to be ready", tc.addKey, tc.addValue)
			err := s.waitAndVerifyNodes(tc.verifyFunc, tc.addValue)
			require.NoError(s.t, err, "Node don't came up correctly for SchedulingLabels test "+tc.name)
			s.verifyNodeClaim(s.testConfig.NodePool.Name, karpenterv1.CapacityTypeOnDemand,
				s.testConfig.OCINodeClass.ImageId)
			err = s.checkPodsReady(s.testConfig.TestDeployment.Name, int(s.testConfig.TestDeployment.Replicas))
			require.NoError(s.t, err, "All pods should be running after SchedulingLabels test "+tc.name)
			s.t.Log("SchedulingLabels test successful for " + tc.name)
		})
	}
}

func (s *E2ETestSuite) TestShapeConfig() {
	s.t.Log("Start ShapeConfig testing")
	s.ensureDeploymentReplicas(s.testConfig.TestDeployment.Name, s.testConfig.Namespace,
		s.testConfig.TestDeployment.Replicas)
	nodePool := &karpenterv1.NodePool{}
	require.NoError(s.t, s.ctrlClient.Get(s.ctx, client.ObjectKey{Name: s.testConfig.NodePool.Name}, nodePool))

	cases := []struct {
		name         string
		patchFunc    func(*ociv1beta1.OCINodeClass)
		verifyFunc   func(*corev1.Node, any) bool
		capacityType string
		expected     string
	}{
		{
			name: "ShapeConfigAdd",
			patchFunc: func(p *ociv1beta1.OCINodeClass) {
				p.Spec.ShapeConfigs = createShapeConfig(s.testConfig.OCINodeClass.ShapeConfigs)
			},
			verifyFunc:   s.verifyShapeConfig,
			capacityType: karpenterv1.CapacityTypeOnDemand,
			expected:     "VM.Standard.E4.Flex.16o.128g.1_8b",
		},
		{
			name: "ShapeConfigDrift",
			patchFunc: func(p *ociv1beta1.OCINodeClass) {
				p.Spec.ShapeConfigs = createShapeConfig(s.testConfig.DriftTestData.DriftShapeConfigs)
			},
			verifyFunc:   s.verifyShapeConfig,
			capacityType: karpenterv1.CapacityTypeSpot,
			expected:     "VM.Standard.E4.Flex.4o.32g.1_1b",
		},
	}

	s.patchAndVerifyShapeConfigs(cases, nodePool)
}

func (s *E2ETestSuite) patchAndVerifyShapeConfigs(cases []struct {
	name         string
	patchFunc    func(*ociv1beta1.OCINodeClass)
	verifyFunc   func(*corev1.Node, any) bool
	capacityType string
	expected     string
}, nodePool *karpenterv1.NodePool) {
	for _, tc := range cases {
		s.t.Run(tc.name, func(t *testing.T) {
			t.Logf("Start %s shape config testing", tc.name)
			require.NoError(s.t, s.PatchNodePoolRequirements(nodePool, []string{corev1.LabelInstanceTypeStable,
				karpenterv1.CapacityTypeLabelKey}, map[string][]string{
				ociv1beta1.OciInstanceShape:      {"VM.Standard.E4.Flex"},
				karpenterv1.CapacityTypeLabelKey: {tc.capacityType}}),
				"nodepool should be patched successfully")
			require.NoError(t, s.patchOCINodeClass(tc.patchFunc), "Failed to patch OCINodeClass for %s", tc.name)

			err := s.waitAndVerifyNodes(tc.verifyFunc, tc.expected)
			require.NoError(s.t, err, "Nodes should reflect the shape config change for %s", tc.name)
			s.verifyNodeClaim(s.testConfig.NodePool.Name, tc.capacityType, s.testConfig.OCINodeClass.ImageId)

			err = s.checkPodsReady(s.testConfig.TestDeployment.Name, int(s.testConfig.TestDeployment.Replicas))
			require.NoError(s.t, err, "All pods should be running after %s test", tc.name)

			s.t.Logf("%s shape config test successful", tc.name)
		})
	}
}

func (s *E2ETestSuite) TestAgentConfig() {
	s.t.Run("AgentConfig", func(t *testing.T) {
		t.Log("Start AgentConfig testing")
		s.ensureDeploymentReplicas(s.testConfig.TestDeployment.Name, s.testConfig.Namespace,
			s.testConfig.TestDeployment.Replicas)
		nodePool := &karpenterv1.NodePool{}
		require.NoError(t, s.ctrlClient.Get(s.ctx, client.ObjectKey{Name: s.testConfig.NodePool.Name}, nodePool))

		expectedPlugins := []string{"Compute Instance Monitoring"}
		require.NoError(t, s.patchOCINodeClass(func(p *ociv1beta1.OCINodeClass) {
			p.Spec.AgentPlugins = expectedPlugins
		}), "Failed to patch OCINodeClass with agentPlugins")

		err := s.waitAndVerifyNodes(s.verifyAgentConfig, expectedPlugins)
		require.NoError(t, err, "Nodes should reflect the agentPlugins configuration")

		err = s.checkPodsReady(s.testConfig.TestDeployment.Name, int(s.testConfig.TestDeployment.Replicas))
		require.NoError(t, err, "All pods should be running after AgentConfig test")

		// Reset agentPlugins so it does not leak into subsequent tests.
		require.NoError(t, s.patchOCINodeClass(func(p *ociv1beta1.OCINodeClass) {
			p.Spec.AgentPlugins = nil
		}), "Failed to reset OCINodeClass agentPlugins")
		t.Log("AgentConfig test successful")
	})
}

func (s *E2ETestSuite) verifyAgentConfig(node *corev1.Node, expected any) bool {
	expectedPlugins := expected.([]string)
	instance, err := s.getInstance(node)
	require.NoError(s.t, err, "Should be able to get instance details")
	if instance.AgentConfig == nil {
		s.t.Logf("Instance %s has no AgentConfig yet", *instance.Id)
		return false
	}
	enabled := make(map[string]bool)
	for _, plugin := range instance.AgentConfig.PluginsConfig {
		if plugin.Name != nil &&
			plugin.DesiredState == ocicore.InstanceAgentPluginConfigDetailsDesiredStateEnabled {
			enabled[*plugin.Name] = true
		}
	}
	for _, name := range expectedPlugins {
		if !enabled[name] {
			s.t.Logf("Plugin %q not yet ENABLED on instance %s; enabled=%v", name, *instance.Id, enabled)
			return false
		}
	}
	return true
}

func (s *E2ETestSuite) TestFlexShapeMultipleVnics() {
	s.t.Log("Start Flex Shape Multiple Vnics testing")
	s.ensureDeploymentReplicas(s.testConfig.TestDeployment.Name, s.testConfig.Namespace,
		s.testConfig.TestDeployment.Replicas)
	nodePool := &karpenterv1.NodePool{}
	require.NoError(s.t, s.ctrlClient.Get(s.ctx, client.ObjectKey{Name: s.testConfig.NodePool.Name}, nodePool))

	cases := []struct {
		name         string
		patchFunc    func(*ociv1beta1.OCINodeClass)
		verifyFunc   func(*corev1.Node, any) bool
		capacityType string
		expected     string
	}{
		{
			name: "FexShapeMultipleVnicsTest",
			patchFunc: func(p *ociv1beta1.OCINodeClass) {
				p.Spec.ShapeConfigs = createShapeConfig(s.testConfig.OCINodeClass.ShapeConfigs)
				newSecondaryVnicList := make([]*ociv1beta1.SecondaryVnicConfig, 0)
				newSecondaryVnicList = append(newSecondaryVnicList, p.Spec.NetworkConfig.SecondaryVnicConfigs[0])
				newSecondaryVnicConfig := p.Spec.NetworkConfig.SecondaryVnicConfigs[0].DeepCopy()
				newSecondaryVnicConfig.VnicDisplayName = lo.ToPtr("SVnic2")
				newSecondaryVnicList = append(newSecondaryVnicList, newSecondaryVnicConfig)

				p.Spec.NetworkConfig.SecondaryVnicConfigs = newSecondaryVnicList
			},
			verifyFunc:   s.verifyShapeConfig,
			capacityType: karpenterv1.CapacityTypeOnDemand,
			expected:     "VM.Standard.E4.Flex.8o.64g.1_1b",
		},
	}

	s.patchAndVerifyShapeConfigs(cases, nodePool)
}

func (s *E2ETestSuite) TestCapacityReservation() {
	s.t.Log("Start CapacityReservation testing")
	s.ensureDeploymentReplicas(s.testConfig.TestDeployment.Name,
		s.testConfig.Namespace, s.testConfig.TestDeployment.Replicas)
	nodePool := &karpenterv1.NodePool{}
	require.NoError(s.t, s.ctrlClient.Get(s.ctx, client.ObjectKey{Name: s.testConfig.NodePool.Name}, nodePool))

	cases := []struct {
		name       string
		patchFunc  func(*ociv1beta1.OCINodeClass)
		verifyFunc func(*corev1.Node, any) bool
		expected   capacityReservationExpectedResult
	}{
		{
			name: "CapacityReservationAdd",
			patchFunc: func(p *ociv1beta1.OCINodeClass) {
				p.Spec.CapacityReservationConfigs = []*ociv1beta1.CapacityReservationConfig{
					{
						CapacityReservationFilter: &ociv1beta1.OciResourceSelectorTerm{
							CompartmentId: lo.ToPtr(s.testConfig.CompartmentID),
							DisplayName:   lo.ToPtr(s.testConfig.OCINodeClass.CapacityReservationName),
						},
					},
				}
				p.Spec.KubeletConfig = nil
				p.Spec.ShapeConfigs = createShapeConfig([]ociv1beta1.ShapeConfig{
					{
						Ocpus:       common.Float32(2),
						MemoryInGbs: common.Float32(32),
					},
				})
			},
			verifyFunc: s.verifyCapacityReservation,
			expected: capacityReservationExpectedResult{
				capacityReservationId:   s.testConfig.OCINodeClass.CapacityReservationId,
				capacityReservationName: s.testConfig.OCINodeClass.CapacityReservationName,
				shape:                   "VM.Standard.E5.Flex",
			},
		},
		{
			name: "CapacityReservationDrift",
			patchFunc: func(p *ociv1beta1.OCINodeClass) {
				p.Spec.CapacityReservationConfigs = []*ociv1beta1.CapacityReservationConfig{
					{
						CapacityReservationId: lo.ToPtr(s.testConfig.DriftTestData.DriftCapacityReservationId),
					},
				}
				p.Spec.ShapeConfigs = nil
			},
			verifyFunc: s.verifyCapacityReservation,
			expected: capacityReservationExpectedResult{
				capacityReservationId:   s.testConfig.DriftTestData.DriftCapacityReservationId,
				capacityReservationName: s.testConfig.DriftTestData.DriftCapacityReservationName,
				shape:                   "VM.Standard2.2",
			},
		},
	}

	require.NoError(s.t, s.PatchNodePoolRequirements(nodePool, []string{corev1.LabelInstanceTypeStable,
		karpenterv1.CapacityTypeLabelKey, ociv1beta1.OciInstanceShape, ociv1beta1.OciFlexShape},
		map[string][]string{ociv1beta1.OciInstanceShape: {"VM.Standard.E5.Flex", "VM.Standard2.2"},
			karpenterv1.CapacityTypeLabelKey: {karpenterv1.CapacityTypeReserved}}),
		"nodepool should be patched successfully")
	conditions := expectedConditions.Conditions
	expectedCond := ociv1beta1.OCINodeClassStatus{
		Conditions: append(conditions, status.Condition{
			Type:   "CapacityReservation",
			Status: "True",
			Reason: "CapacityReservation",
		}),
	}
	for _, tc := range cases {
		s.t.Run(tc.name, func(t *testing.T) {
			t.Logf("Start %s capacity reservation testing", tc.name)
			require.NoError(t, s.patchOCINodeClass(tc.patchFunc), "Failed to patch OCINodeClass for %s", tc.name)

			err := s.waitAndVerifyNodes(tc.verifyFunc, tc.expected)
			require.NoError(s.t, err, "Nodes should reflect the capacity reservation change for %s", tc.name)
			s.verifyNodeClaim(s.testConfig.NodePool.Name, karpenterv1.CapacityTypeReserved,
				s.testConfig.OCINodeClass.ImageId)

			err = s.checkPodsReady(s.testConfig.TestDeployment.Name, int(s.testConfig.TestDeployment.Replicas))
			require.NoError(s.t, err, "All pods should be running after %s test", tc.name)

			nodeClass, err := s.GetOciNodeClass(s.testConfig.OCINodeClass.Name)
			require.NoError(s.t, err, "should be able to get nodeclass")

			s.verifyOciNodeClassStatusConditions(nodeClass, expectedCond)
			s.verifyOciNodeClassStatusCapacityReservation(nodeClass, &tc.expected)

			s.t.Logf("%s capacity reservation test successful", tc.name)
		})
	}
	require.NoError(s.t, s.patchOCINodeClass(func(p *ociv1beta1.OCINodeClass) {
		p.Spec.CapacityReservationConfigs = nil
	}), "Failed to patch OCINodeClass")
	time.Sleep(10 * time.Second)
	nodeClass, err := s.GetOciNodeClass(s.testConfig.OCINodeClass.Name)
	require.NoError(s.t, err, "should be able to get nodeclass")
	s.verifyOciNodeClassStatusConditions(nodeClass, expectedConditions)
	s.verifyOciNodeClassStatusCapacityReservation(nodeClass, nil)
	s.t.Log("removing capacity reservation removes the capacity reservation status in nodeclass")

}

// TestCapacityReservationFull fills a capacity reservation outside Karpenter after KPO has resolved
// it with a free slot, as another cluster sharing the reservation would, then scales up a workload
// that prefers the reservation. KPO must give up the full reservation and the pod must run on the
// on-demand overflow NodePool within the fallback timeout, without a KPO restart.
func (s *E2ETestSuite) TestCapacityReservationFull() {
	cfg := s.testConfig.CapacityReservationFullTest
	if cfg.UnusedCapacityReservationName == "" {
		s.t.Log("Skipping CapacityReservationFull test because " +
			"CapacityReservationFullTest.UnusedCapacityReservationName is empty")
		return
	}
	karpenterNamespace := lo.CoalesceOrEmpty(cfg.KarpenterNamespace, "karpenter")
	fallbackTimeout := time.Duration(lo.CoalesceOrEmpty(cfg.FallbackTimeoutMinutes, 10)) * time.Minute

	s.t.Run("CapacityReservationFull", func(t *testing.T) {
		reservation := s.getUnusedCapacityReservation(t, cfg.UnusedCapacityReservationName)
		reservedConfig := reservation.InstanceReservationConfigs[0]

		s.createCapacityReservationFullNodeClass(t, lo.CoalesceOrEmpty(cfg.NodeClassToCopy, s.testConfig.OCINodeClass.Name),
			cfg.UnusedCapacityReservationName, reservedConfig)
		s.createCapacityReservationFullNodePool(t, "reserved", *reservedConfig.InstanceShape,
			karpenterv1.CapacityTypeReserved, 100)
		overflowPool := s.createCapacityReservationFullNodePool(t, "overflow", *reservedConfig.InstanceShape,
			karpenterv1.CapacityTypeOnDemand, 50)
		s.waitForNodeClassCapacityReservation(t, capacityReservationFullName, *reservation.Id)

		s.fillCapacityReservation(t, cfg, reservation)
		karpenterPodsBefore := s.karpenterPodRestarts(t, karpenterNamespace)

		scaledUpAt := time.Now()
		s.createCapacityReservationFullDeployment(t)
		node := s.waitForCapacityReservationFullPodNode(t, fallbackTimeout)
		t.Logf("pod running on node %s (NodePool %s, capacity type %s) %s after scale-up", node.Name,
			node.Labels[NodePoolLabel], node.Labels[karpenterv1.CapacityTypeLabelKey],
			time.Since(scaledUpAt).Round(time.Second))

		require.Equal(t, overflowPool, node.Labels[NodePoolLabel], "pod should run on the overflow NodePool")
		require.Equal(t, karpenterv1.CapacityTypeOnDemand, node.Labels[karpenterv1.CapacityTypeLabelKey])
		instance, err := s.getInstance(node)
		require.NoError(t, err, "should be able to get the overflow instance")
		require.Nil(t, instance.CapacityReservationId, "overflow instance should not be in a capacity reservation")
		require.Equal(t, karpenterPodsBefore, s.karpenterPodRestarts(t, karpenterNamespace),
			"KPO should recover without a restart")
	})
}

const (
	capacityReservationFullName  = "e2e-capacity-reservation-full"
	capacityReservationFullLabel = "karpenter-e2e/capacity-reservation-full"
)

func (s *E2ETestSuite) getUnusedCapacityReservation(t *testing.T,
	displayName string) ocicore.ComputeCapacityReservation {
	reservationId := s.findActiveCapacityReservation(t, displayName)

	// A filler instance from an earlier run can still count while it terminates.
	var reservation ocicore.ComputeCapacityReservation
	require.Eventually(t, func() bool {
		getResp, err := s.computeClient.GetComputeCapacityReservation(s.ctx,
			ocicore.GetComputeCapacityReservationRequest{CapacityReservationId: reservationId})
		if err != nil {
			return false
		}
		reservation = getResp.ComputeCapacityReservation
		return lo.EveryBy(reservation.InstanceReservationConfigs, func(c ocicore.InstanceReservationConfig) bool {
			return *c.UsedCount == 0
		})
	}, ResourceCreationTimeout, PollInterval, "capacity reservation %s should have no instance in use", displayName)
	require.Len(t, reservation.InstanceReservationConfigs, 1,
		"capacity reservation %s should have exactly one instance configuration", displayName)
	return reservation
}

func (s *E2ETestSuite) findActiveCapacityReservation(t *testing.T, displayName string) *string {
	request := ocicore.ListComputeCapacityReservationsRequest{CompartmentId: &s.testConfig.CompartmentID}
	for {
		listResp, err := s.computeClient.ListComputeCapacityReservations(s.ctx, request)
		require.NoError(t, err, "should be able to list capacity reservations")
		if summary, found := lo.Find(listResp.Items, func(item ocicore.ComputeCapacityReservationSummary) bool {
			return *item.DisplayName == displayName &&
				item.LifecycleState == ocicore.ComputeCapacityReservationLifecycleStateActive
		}); found {
			return summary.Id
		}
		if listResp.OpcNextPage == nil {
			require.FailNow(t, "capacity reservation not found",
				"capacity reservation %s should be active in %s", displayName, s.testConfig.CompartmentID)
		}
		request.Page = listResp.OpcNextPage
	}
}

func (s *E2ETestSuite) createCapacityReservationFullNodeClass(t *testing.T, baseNodeClassName string,
	reservationName string, reservedConfig ocicore.InstanceReservationConfig) {
	base, err := s.GetOciNodeClass(baseNodeClassName)
	require.NoError(t, err, "should be able to get base OCINodeClass %s", baseNodeClassName)

	spec := base.Spec.DeepCopy()
	spec.CapacityReservationConfigs = []*ociv1beta1.CapacityReservationConfig{{
		CapacityReservationFilter: &ociv1beta1.OciResourceSelectorTerm{
			CompartmentId: lo.ToPtr(s.testConfig.CompartmentID),
			DisplayName:   lo.ToPtr(reservationName),
		},
	}}
	spec.ShapeConfigs = nil
	if shapeConfig := reservedConfig.InstanceShapeConfig; shapeConfig != nil {
		spec.ShapeConfigs = []*ociv1beta1.ShapeConfig{{Ocpus: shapeConfig.Ocpus, MemoryInGbs: shapeConfig.MemoryInGBs}}
	}

	nodeClass := &ociv1beta1.OCINodeClass{ObjectMeta: metav1.ObjectMeta{Name: capacityReservationFullName}, Spec: *spec}
	require.NoError(t, s.ctrlClient.Create(s.ctx, nodeClass), "should be able to create OCINodeClass")
	t.Cleanup(func() {
		if err := s.deleteClusterScopedByName(capacityReservationFullName, func() client.Object {
			return &ociv1beta1.OCINodeClass{}
		}); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("failed to delete OCINodeClass %s: %v", capacityReservationFullName, err)
		}
	})
}

// createCapacityReservationFullNodePool creates a NodePool of the reserved shape and capacity type
// on the test's OCINodeClass, taints it so only the test's workload lands there, and deletes it and
// its NodeClaims when the test ends. It returns the NodePool name.
func (s *E2ETestSuite) createCapacityReservationFullNodePool(t *testing.T, suffix string, shape string,
	capacityType string, weight int32) string {
	name := capacityReservationFullName + "-" + suffix
	consolidateAfter := time.Minute
	nodePool := &karpenterv1.NodePool{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: karpenterv1.NodePoolSpec{
			Template: karpenterv1.NodeClaimTemplate{
				ObjectMeta: karpenterv1.ObjectMeta{Labels: map[string]string{capacityReservationFullLabel: TrueStr}},
				Spec: karpenterv1.NodeClaimTemplateSpec{
					Requirements: []karpenterv1.NodeSelectorRequirementWithMinValues{
						{Key: ociv1beta1.OciInstanceShape, Operator: corev1.NodeSelectorOpIn, Values: []string{shape}},
						{Key: karpenterv1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn,
							Values: []string{capacityType}},
					},
					Taints: []corev1.Taint{{Key: capacityReservationFullLabel, Value: TrueStr,
						Effect: corev1.TaintEffectNoSchedule}},
					NodeClassRef: &karpenterv1.NodeClassReference{Kind: "OCINodeClass",
						Name: capacityReservationFullName, Group: "oci.oraclecloud.com"},
				},
			},
			Disruption: karpenterv1.Disruption{
				ConsolidationPolicy: karpenterv1.ConsolidationPolicyWhenEmpty,
				ConsolidateAfter:    karpenterv1.NillableDuration{Duration: &consolidateAfter},
			},
			Weight: lo.ToPtr(weight),
		},
	}
	require.NoError(t, s.ctrlClient.Create(s.ctx, nodePool), "should be able to create NodePool %s", name)
	t.Cleanup(func() {
		s.deleteNodeClaimsOfNodePool(t, name)
		if err := s.deleteClusterScopedByName(name, func() client.Object {
			return &karpenterv1.NodePool{}
		}); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("failed to delete NodePool %s: %v", name, err)
		}
	})
	return name
}

func (s *E2ETestSuite) deleteNodeClaimsOfNodePool(t *testing.T, nodePoolName string) {
	labels := client.MatchingLabels{NodePoolLabel: nodePoolName}
	var nodeClaims karpenterv1.NodeClaimList
	require.NoError(t, s.ctrlClient.List(s.ctx, &nodeClaims, labels))
	for i := range nodeClaims.Items {
		if err := s.ctrlClient.Delete(s.ctx, &nodeClaims.Items[i]); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("failed to delete NodeClaim %s: %v", nodeClaims.Items[i].Name, err)
		}
	}
	require.Eventually(t, func() bool {
		var remaining karpenterv1.NodeClaimList
		return s.ctrlClient.List(s.ctx, &remaining, labels) == nil && len(remaining.Items) == 0
	}, TestTimeout, PollInterval, "NodeClaims of NodePool %s should be deleted", nodePoolName)
}

func (s *E2ETestSuite) waitForNodeClassCapacityReservation(t *testing.T, nodeClassName string,
	reservationId string) {
	require.Eventually(t, func() bool {
		nodeClass, err := s.GetOciNodeClass(nodeClassName)
		return err == nil && lo.ContainsBy(nodeClass.Status.CapacityReservations,
			func(r ociv1beta1.CapacityReservation) bool { return r.CapacityReservationId == reservationId })
	}, ResourceCreationTimeout, PollInterval, "OCINodeClass %s should resolve capacity reservation %s",
		nodeClassName, reservationId)
}

// fillCapacityReservation takes every slot of the reservation with an instance that never joins the
// cluster, and terminates it when the test ends.
func (s *E2ETestSuite) fillCapacityReservation(t *testing.T, cfg CapacityReservationFullTestConfig,
	reservation ocicore.ComputeCapacityReservation) {
	reservedConfig := reservation.InstanceReservationConfigs[0]
	details := ocicore.LaunchInstanceDetails{
		AvailabilityDomain:    reservation.AvailabilityDomain,
		CompartmentId:         reservation.CompartmentId,
		CapacityReservationId: reservation.Id,
		FaultDomain:           reservedConfig.FaultDomain,
		Shape:                 reservedConfig.InstanceShape,
		DisplayName:           lo.ToPtr(capacityReservationFullName + "-filler"),
		SourceDetails:         ocicore.InstanceSourceViaImageDetails{ImageId: lo.ToPtr(cfg.FillerInstanceImageId)},
		CreateVnicDetails: &ocicore.CreateVnicDetails{
			SubnetId:       lo.ToPtr(cfg.FillerInstanceSubnetId),
			AssignPublicIp: lo.ToPtr(false),
		},
	}
	if shapeConfig := reservedConfig.InstanceShapeConfig; shapeConfig != nil {
		details.ShapeConfig = &ocicore.LaunchInstanceShapeConfigDetails{
			Ocpus: shapeConfig.Ocpus, MemoryInGBs: shapeConfig.MemoryInGBs}
	}

	for range *reservedConfig.ReservedCount {
		launchResp, err := s.computeClient.LaunchInstance(s.ctx,
			ocicore.LaunchInstanceRequest{LaunchInstanceDetails: details})
		require.NoError(t, err, "should be able to launch an instance into capacity reservation %s", *reservation.Id)
		fillerId := launchResp.Instance.Id
		t.Logf("launched instance %s outside Karpenter into capacity reservation %s", *fillerId, *reservation.Id)
		t.Cleanup(func() {
			_, err := s.computeClient.TerminateInstance(s.ctx, ocicore.TerminateInstanceRequest{
				InstanceId: fillerId, PreserveBootVolume: lo.ToPtr(false)})
			if err != nil {
				t.Errorf("failed to terminate instance %s: %v", *fillerId, err)
			}
		})
	}

	require.Eventually(t, func() bool {
		getResp, err := s.computeClient.GetComputeCapacityReservation(s.ctx,
			ocicore.GetComputeCapacityReservationRequest{CapacityReservationId: reservation.Id})
		return err == nil && *getResp.InstanceReservationConfigs[0].UsedCount >= *reservedConfig.ReservedCount
	}, ResourceCreationTimeout, PollInterval, "capacity reservation %s should be full", *reservation.Id)
}

// karpenterPodRestarts maps each KPO controller pod UID to its container restart count, so two
// snapshots differ when a pod was replaced or restarted.
func (s *E2ETestSuite) karpenterPodRestarts(t *testing.T, namespace string) map[string]int32 {
	var pods corev1.PodList
	require.NoError(t, s.ctrlClient.List(s.ctx, &pods, client.InNamespace(namespace),
		client.MatchingLabels{"app.kubernetes.io/name": "karpenter"}), "should be able to list KPO pods")
	require.NotEmpty(t, pods.Items, "KPO pods should run in namespace %s", namespace)
	restarts := make(map[string]int32, len(pods.Items))
	for _, pod := range pods.Items {
		restarts[string(pod.UID)] = lo.SumBy(pod.Status.ContainerStatuses,
			func(c corev1.ContainerStatus) int32 { return c.RestartCount })
	}
	return restarts
}

func (s *E2ETestSuite) createCapacityReservationFullDeployment(t *testing.T) {
	cpuRequest := resource.MustParse(lo.CoalesceOrEmpty(s.testConfig.TestDeployment.CPUReq, "100m"))
	labels := map[string]string{"app": capacityReservationFullName}
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: capacityReservationFullName, Namespace: s.testConfig.Namespace},
		Spec: appsv1.DeploymentSpec{
			Replicas: lo.ToPtr(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					TerminationGracePeriodSeconds: lo.ToPtr(int64(0)),
					NodeSelector:                  map[string]string{capacityReservationFullLabel: TrueStr},
					Tolerations: []corev1.Toleration{{Key: capacityReservationFullLabel, Operator: corev1.TolerationOpEqual,
						Value: TrueStr, Effect: corev1.TaintEffectNoSchedule}},
					Containers: []corev1.Container{{
						Name:      capacityReservationFullName,
						Image:     s.testConfig.TestDeployment.Image,
						Command:   []string{"/bin/sh", "-c", "while true; do sleep 5; done"},
						Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: cpuRequest}},
					}},
				},
			},
		},
	}
	require.NoError(t, s.ctrlClient.Create(s.ctx, deployment), "should be able to create Deployment")
	t.Cleanup(func() {
		if err := s.ctrlClient.Delete(s.ctx, deployment); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("failed to delete Deployment %s: %v", capacityReservationFullName, err)
		}
	})
}

func (s *E2ETestSuite) waitForCapacityReservationFullPodNode(t *testing.T, timeout time.Duration) *corev1.Node {
	var node corev1.Node
	err := wait.PollUntilContextTimeout(s.ctx, PollInterval, timeout, true, func(context.Context) (bool, error) {
		var pods corev1.PodList
		if err := s.ctrlClient.List(s.ctx, &pods, client.InNamespace(s.testConfig.Namespace),
			client.MatchingLabels{"app": capacityReservationFullName}); err != nil {
			return false, nil
		}
		pod, running := lo.Find(pods.Items, func(p corev1.Pod) bool {
			return p.Status.Phase == corev1.PodRunning && p.Spec.NodeName != ""
		})
		if !running {
			return false, nil
		}
		return s.ctrlClient.Get(s.ctx, client.ObjectKey{Name: pod.Spec.NodeName}, &node) == nil, nil
	})
	require.NoError(t, err, "pod should run on other capacity within %s", timeout)
	return &node
}

func (s *E2ETestSuite) TestComputeCluster() {
	s.t.Log("Start ComputeCluster testing")
	s.ensureDeploymentReplicas(s.testConfig.TestDeployment.Name,
		s.testConfig.Namespace, s.testConfig.TestDeployment.Replicas)
	nodePool := &karpenterv1.NodePool{}
	require.NoError(s.t, s.ctrlClient.Get(s.ctx, client.ObjectKey{Name: s.testConfig.NodePool.Name}, nodePool))
	require.NoError(s.t, s.PatchNodePoolRequirements(nodePool, []string{corev1.LabelInstanceTypeStable,
		karpenterv1.CapacityTypeLabelKey, ociv1beta1.OciInstanceShape},
		map[string][]string{ociv1beta1.OciInstanceShape: {"BM.Optimized3.36"},
			karpenterv1.CapacityTypeLabelKey: {karpenterv1.CapacityTypeOnDemand}}),
		"nodepool should be patched successfully")

	cases := []struct {
		name       string
		patchFunc  func(*ociv1beta1.OCINodeClass)
		verifyFunc func(*corev1.Node, any) bool
		expected   string
	}{
		{
			name: "ComputeClusterAdd",
			patchFunc: func(p *ociv1beta1.OCINodeClass) {
				p.Spec.ComputeClusterConfig = &ociv1beta1.ComputeClusterConfig{
					ComputeClusterFilter: &ociv1beta1.OciResourceSelectorTerm{
						CompartmentId: lo.ToPtr(s.testConfig.CompartmentID),
						DisplayName:   lo.ToPtr(s.testConfig.OCINodeClass.ComputeClusterName),
					},
				}
			},
			verifyFunc: s.verifyComputeCluster,
			expected:   s.testConfig.OCINodeClass.ComputeClusterId,
		},
	}
	conditions := expectedConditions.Conditions
	expectedCond := ociv1beta1.OCINodeClassStatus{
		Conditions: append(conditions, status.Condition{
			Type:   "ComputeCluster",
			Status: "True",
			Reason: "ComputeCluster",
		}),
	}

	for _, tc := range cases {
		s.t.Run(tc.name, func(t *testing.T) {
			t.Logf("Start %s compute cluster testing", tc.name)
			require.NoError(t, s.patchOCINodeClass(tc.patchFunc), "Failed to patch OCINodeClass for %s", tc.name)

			err := s.waitAndVerifyNodes(tc.verifyFunc, tc.expected)
			require.NoError(s.t, err, "Nodes should reflect the compute cluster change for %s", tc.name)
			s.verifyNodeClaim(s.testConfig.NodePool.Name, karpenterv1.CapacityTypeOnDemand,
				s.testConfig.DriftTestData.DriftImageId)

			err = s.checkPodsReady(s.testConfig.TestDeployment.Name, int(s.testConfig.TestDeployment.Replicas))
			require.NoError(s.t, err, "All pods should be running after %s test", tc.name)

			nodeClass, err := s.GetOciNodeClass(s.testConfig.OCINodeClass.Name)
			require.NoError(s.t, err, "should be able to get nodeclass")
			s.verifyOciNodeClassStatusConditions(nodeClass, expectedCond)
			s.verifyOciNodeClassStatusComputeCluster(nodeClass, s.testConfig.OCINodeClass.ComputeClusterId,
				s.testConfig.OCINodeClass.ComputeClusterName)
			s.t.Logf("%s compute cluster test successful", tc.name)
		})
	}
}

func (s *E2ETestSuite) TestDriftDetection() {
	s.t.Log("Start DriftDetection testing")
	nodePool := &karpenterv1.NodePool{}
	require.NoError(s.t, s.ctrlClient.Get(s.ctx, client.ObjectKey{Name: s.testConfig.NodePool.Name}, nodePool))
	require.NoError(s.t, s.PatchNodePoolRequirements(nodePool, []string{corev1.LabelInstanceTypeStable,
		karpenterv1.CapacityTypeLabelKey, ociv1beta1.OciInstanceShape},
		map[string][]string{ociv1beta1.OciInstanceShape: {"VM.Standard2.4"},
			karpenterv1.CapacityTypeLabelKey: {karpenterv1.CapacityTypeOnDemand}}),
		"nodepool should be patched successfully")
	s.ensureDeploymentReplicas(s.testConfig.TestDeployment.Name, s.testConfig.Namespace,
		s.testConfig.TestDeployment.Replicas)
	userData := map[string]string{"user_data": "I2Nsb3VkLWNvbmZpZwpydW5jbWQ6Ci0gb2tlIGJvb3RzdHJhcA=="}
	cases := []struct {
		name       string
		patchFunc  func(*ociv1beta1.OCINodeClass)
		verifyFunc func(*corev1.Node, any) bool
		expected   any
		imageId    string
	}{
		{
			name: "ubuntuImage",
			patchFunc: func(p *ociv1beta1.OCINodeClass) {
				p.Spec.VolumeConfig.BootVolumeConfig.ImageConfig.ImageId = &s.testConfig.OCINodeClass.UbuntuImagId
				p.Spec.VolumeConfig.BootVolumeConfig.ImageConfig.ImageFilter = nil
				p.Spec.Metadata = userData
			},
			verifyFunc: s.verifyImageId,
			expected:   s.testConfig.OCINodeClass.UbuntuImagId,
			imageId:    s.testConfig.OCINodeClass.UbuntuImagId,
		},
		{
			name: "customImage",
			patchFunc: func(p *ociv1beta1.OCINodeClass) {
				p.Spec.VolumeConfig.BootVolumeConfig.ImageConfig.ImageId = nil
				p.Spec.Metadata = nil
				p.Spec.VolumeConfig.BootVolumeConfig.ImageConfig.ImageFilter = &ociv1beta1.ImageSelectorTerm{
					OsFilter:        s.testConfig.OCINodeClass.ImageOsFilter,
					OsVersionFilter: s.testConfig.OCINodeClass.ImageOsVersionFilter,
					CompartmentId:   &s.testConfig.CompartmentID,
				}

			},
			verifyFunc: s.verifyImageId,
			expected:   s.testConfig.OCINodeClass.CustomImagId,
			imageId:    s.testConfig.OCINodeClass.CustomImagId,
		},
		{
			name: "olImageId",
			patchFunc: func(p *ociv1beta1.OCINodeClass) {
				p.Spec.VolumeConfig.BootVolumeConfig.ImageConfig.ImageId = &s.testConfig.DriftTestData.DriftImageId
				p.Spec.VolumeConfig.BootVolumeConfig.ImageConfig.ImageFilter = nil
			},
			verifyFunc: s.verifyImageId,
			expected:   s.testConfig.DriftTestData.DriftImageId,
			imageId:    s.testConfig.DriftTestData.DriftImageId,
		},
		{
			name: "kmsKeyId",
			patchFunc: func(p *ociv1beta1.OCINodeClass) {
				p.Spec.VolumeConfig.BootVolumeConfig.KmsKeyConfig.KmsKeyId = &s.testConfig.DriftTestData.DriftKmsKey
			},
			verifyFunc: s.verifyKmsKeyId,
			expected:   s.testConfig.DriftTestData.DriftKmsKey,
			imageId:    s.testConfig.DriftTestData.DriftImageId,
		},
		{
			name: "primaryVnicSubnet",
			patchFunc: func(p *ociv1beta1.OCINodeClass) {
				p.Spec.NetworkConfig.PrimaryVnicConfig.SubnetConfig.SubnetId = &s.testConfig.DriftTestData.DriftSubnetID
				p.Spec.NetworkConfig.PrimaryVnicConfig.SubnetConfig.SubnetFilter = nil
			},
			verifyFunc: s.verifyPrimaryVnicSubnet,
			expected:   s.testConfig.DriftTestData.DriftSubnetID,
			imageId:    s.testConfig.DriftTestData.DriftImageId,
		},
		{
			name: "primaryVnicNsg",
			patchFunc: func(p *ociv1beta1.OCINodeClass) {
				p.Spec.NetworkConfig.PrimaryVnicConfig.NetworkSecurityGroupConfigs = lo.Map(
					s.testConfig.DriftTestData.DriftNsg, func(item string, _ int) *ociv1beta1.NetworkSecurityGroupConfig {
						return &ociv1beta1.NetworkSecurityGroupConfig{NetworkSecurityGroupId: &item}
					})
			},
			verifyFunc: s.verifyPrimaryVnicNsg,
			expected:   s.testConfig.DriftTestData.DriftNsg,
			imageId:    s.testConfig.DriftTestData.DriftImageId,
		},
		{
			name: "pvEncryptionInTransit",
			patchFunc: func(p *ociv1beta1.OCINodeClass) {
				p.Spec.VolumeConfig.BootVolumeConfig.PvEncryptionInTransit = &s.testConfig.DriftTestData.DriftPVEncryptionInTransit
			},
			verifyFunc: s.verifyPvEncryptionInTransit,
			expected:   s.testConfig.DriftTestData.DriftPVEncryptionInTransit,
			imageId:    s.testConfig.DriftTestData.DriftImageId,
		},
		{
			name: "bootVolumeSize",
			patchFunc: func(p *ociv1beta1.OCINodeClass) {
				p.Spec.VolumeConfig.BootVolumeConfig.SizeInGBs = &s.testConfig.DriftTestData.DriftBootVolumeSizeInGB
			},
			verifyFunc: s.verifyBootVolumeSize,
			expected:   s.testConfig.DriftTestData.DriftBootVolumeSizeInGB,
			imageId:    s.testConfig.DriftTestData.DriftImageId,
		},
	}

	for _, tc := range cases {
		s.t.Run(tc.name, func(t *testing.T) {
			t.Logf("Start %s drift testing", tc.name)
			err := s.patchOCINodeClass(tc.patchFunc)
			require.NoError(s.t, err, "Failed to patch nodeclass for %s drift", tc.name)

			err = s.waitAndVerifyNodes(tc.verifyFunc, tc.expected)
			require.NoError(s.t, err, "Nodes should be drifted (%s)", tc.name)
			s.verifyNodeClaim(s.testConfig.NodePool.Name, karpenterv1.CapacityTypeOnDemand, tc.imageId)
			err = s.checkPodsReady(s.testConfig.TestDeployment.Name, int(s.testConfig.TestDeployment.Replicas))
			require.NoError(s.t, err, "All pods should be running after SchedulingLabels test "+tc.name)
			s.t.Log("DriftDetection test successful for " + tc.name)
			t.Logf("successfully validated node drifted for %s changed", tc.name)
		})
	}
}

func (s *E2ETestSuite) TestNpnDriftDetection() {
	s.t.Log("Start NPN drift detection testing")
	s.ensureDeploymentReplicas(s.testConfig.TestDeployment.Name, s.testConfig.Namespace,
		s.testConfig.TestDeployment.Replicas)

	cases := []struct {
		name       string
		patchFunc  func(*ociv1beta1.OCINodeClass)
		verifyFunc func(*corev1.Node, any) bool
		expected   any
	}{
		{
			name: "primaryVnicSubnet",
			patchFunc: func(p *ociv1beta1.OCINodeClass) {
				p.Spec.NetworkConfig.PrimaryVnicConfig.SubnetConfig.SubnetId = &s.testConfig.DriftTestData.DriftSubnetID
				p.Spec.NetworkConfig.PrimaryVnicConfig.SubnetConfig.SubnetFilter = nil
			},
			verifyFunc: s.verifyPrimaryVnicSubnet,
			expected:   s.testConfig.DriftTestData.DriftSubnetID,
		},
		{
			name: "primaryVnicNsg",
			patchFunc: func(p *ociv1beta1.OCINodeClass) {
				p.Spec.NetworkConfig.PrimaryVnicConfig.NetworkSecurityGroupConfigs = lo.Map(
					s.testConfig.DriftTestData.DriftNsg,
					func(item string, _ int) *ociv1beta1.NetworkSecurityGroupConfig {
						return &ociv1beta1.NetworkSecurityGroupConfig{NetworkSecurityGroupId: &item}
					})
			},
			verifyFunc: s.verifyPrimaryVnicNsg,
			expected:   s.testConfig.DriftTestData.DriftNsg,
		},
		{
			name: "updateSecondaryVnic",
			patchFunc: func(p *ociv1beta1.OCINodeClass) {
				expectedDriftSubnet := s.testConfig.DriftTestData.DriftSubnetID
				expectedDriftNSGs := s.testConfig.DriftTestData.DriftNsg
				p.Spec.NetworkConfig.SecondaryVnicConfigs[0].SubnetConfig.SubnetId = &expectedDriftSubnet
				p.Spec.NetworkConfig.SecondaryVnicConfigs[0].SubnetConfig.SubnetFilter = nil
				p.Spec.NetworkConfig.SecondaryVnicConfigs[0].NetworkSecurityGroupConfigs = lo.Map(
					expectedDriftNSGs, func(item string, _ int) *ociv1beta1.NetworkSecurityGroupConfig {
						return &ociv1beta1.NetworkSecurityGroupConfig{NetworkSecurityGroupId: &item}
					})
			},
			verifyFunc: s.verifySecondaryVnicUpdate,
			expected: map[string]interface{}{
				"subnet": s.testConfig.DriftTestData.DriftSubnetID,
				"nsgs":   s.testConfig.DriftTestData.DriftNsg,
			},
		},
		{
			name: "addSecondaryVnic",
			patchFunc: func(p *ociv1beta1.OCINodeClass) {
				firstConfig := p.Spec.NetworkConfig.SecondaryVnicConfigs[0]
				if firstConfig != nil {
					secondDisplayName := "SVnic2"
					secondConfig := firstConfig.DeepCopy()
					secondConfig.VnicDisplayName = &secondDisplayName
					secondConfig.SubnetConfig.SubnetId = &s.testConfig.DriftTestData.DriftSubnetID
					secondConfig.SubnetConfig.SubnetFilter = nil
					p.Spec.NetworkConfig.SecondaryVnicConfigs = append(p.Spec.NetworkConfig.SecondaryVnicConfigs, secondConfig)
				}
			},
			verifyFunc: s.verifyAddedSecondaryVnic,
			expected:   nil,
		},
	}

	for _, tc := range cases {
		s.t.Run(tc.name, func(t *testing.T) {
			t.Logf("Start %s drift testing", tc.name)

			err := s.patchOCINodeClass(tc.patchFunc)
			require.NoError(t, err, "Failed to patch OCINodeClass for %s drift", tc.name)

			err = s.waitAndVerifyNodes(tc.verifyFunc, tc.expected)
			require.NoError(t, err, "Nodes should be drifted for %s", tc.name)

			t.Logf("Successfully validated node drifted for %s change", tc.name)
		})
	}
}

func (s *E2ETestSuite) TestCostBasedConsolidation() {
	s.t.Log("Start cost based consolidation testing")
	s.ensureDeploymentReplicas(s.testConfig.TestDeployment.Name, s.testConfig.Namespace,
		s.testConfig.TestDeployment.Replicas)

	initialNodes, err := s.getReadyNodes(map[string]string{
		NodePoolLabel: s.testConfig.NodePool.Name,
	})
	require.NoError(s.t, err, "Could not get initial nodes")
	require.NotZero(s.t, len(initialNodes), "initial nodes size should not be zero")

	instance, err := s.getInstance(&initialNodes[0])
	require.NoError(s.t, err, "Should be able to get instance details")
	s.t.Logf("old shape of the nodes are is: %s", *instance.Shape)

	if *instance.Shape != "VM.Standard2.4" {
		s.t.Log("Initial shape is not VM.Standard2.4, patching NodePool to enforce it")

		// Get NodePool and patch to require only VM.Standard2.4
		nodePool := &karpenterv1.NodePool{}
		err = s.ctrlClient.Get(
			s.ctx,
			client.ObjectKey{Name: s.testConfig.NodePool.Name},
			nodePool,
		)
		require.NoError(s.t, err, "Failed to get NodePool for initial enforcement")

		err = s.PatchNodePoolRequirements(
			nodePool, []string{corev1.LabelInstanceTypeStable},
			map[string][]string{corev1.LabelInstanceTypeStable: {"VM.Standard2.4"}})
		require.NoError(s.t, err, "Failed to patch NodePool to enforce VM.Standard2.4")

		// Wait for node with VM.Standard2.4
		err = s.waitAndVerifyNodes(s.verifyInstanceShape, "VM.Standard2.4")
		require.NoError(s.t, err, "Should provision node with VM.Standard2.4 after enforcement")
		s.t.Log("Enforced initial shape to VM.Standard2.4")
	} else {
		require.Equal(s.t, "VM.Standard2.4", *instance.Shape, "KPO should provision node with lowest cost")
	}

	// Get and patch NodePool for consolidation
	nodePool := &karpenterv1.NodePool{}
	err = s.ctrlClient.Get(
		s.ctx,
		client.ObjectKey{Name: s.testConfig.NodePool.Name},
		nodePool,
	)
	require.NoError(s.t, err, "Failed to get NodePool")

	err = s.PatchNodePoolRequirements(
		nodePool,
		[]string{corev1.LabelInstanceTypeStable, ociv1beta1.OciInstanceShape},
		map[string][]string{corev1.LabelInstanceTypeStable: {"VM.Standard2.4", "VM.Standard2.1", "VM.Standard2.2"}})
	require.NoError(s.t, err, "Failed to update NodePool with new instance types")

	s.t.Logf("adding shapes VM.Standard2.1 and VM.Standard2.2 to the nodepool")

	cases := []struct {
		name       string
		replicas   int32
		verifyFunc func(*corev1.Node, any) bool
		expected   any
	}{
		{
			name:       "cost-disruption-3-replicas",
			replicas:   3,
			verifyFunc: s.verifyInstanceShape,
			expected:   "VM.Standard2.2",
		},
		{
			name:       "utilization-disruption-1-replica",
			replicas:   1,
			verifyFunc: s.verifyInstanceShape,
			expected:   "VM.Standard2.1",
		},
	}

	for _, tc := range cases {
		s.t.Run(tc.name, func(t *testing.T) {
			s.ensureDeploymentReplicas(s.testConfig.TestDeployment.Name, s.testConfig.Namespace, tc.replicas)

			err = s.waitAndVerifyNodes(tc.verifyFunc, tc.expected)
			require.NoError(s.t, err, "Nodes should be disrupted to %s", tc.expected)
			s.verifyNodeClaim(s.testConfig.NodePool.Name, karpenterv1.CapacityTypeOnDemand,
				s.testConfig.DriftTestData.DriftImageId)

			err = s.checkPodsReady(s.testConfig.TestDeployment.Name, int(tc.replicas))
			require.NoError(s.t, err, "All pods should be running after disruption")
			s.t.Logf("%s successful", tc.name)
		})
	}
}

func (s *E2ETestSuite) TestScaleDown() {
	// Fetch the deployment
	s.t.Log("Start Scaledown testing")
	s.t.Run("PodDeletionCostManagement", func(t *testing.T) {
		// Ranking is asynchronous and budgets can leave some nodes unranked.
		require.Eventually(t, func() bool {
			pods := &corev1.PodList{}
			if err := s.ctrlClient.List(s.ctx, pods, client.InNamespace(s.testConfig.Namespace),
				client.MatchingLabels{"app": s.testConfig.TestDeployment.Name}); err != nil {
				t.Logf("Waiting for test pods: %v", err)
				return false
			}
			for _, pod := range pods.Items {
				// Parse decimal (base 10), limited to the signed 32-bit pod deletion-cost range.
				cost, err := strconv.ParseInt(pod.Annotations[corev1.PodDeletionCost], 10, 32)
				if err == nil && cost < 0 && pod.Status.Phase == corev1.PodRunning && pod.DeletionTimestamp.IsZero() {
					return true
				}
			}
			return false
		}, ResourceCreationTimeout, PollInterval,
			"expected a negative deletion cost on a running test Deployment pod before scale-down")
	})
	s.ensureDeploymentReplicas(s.testConfig.TestDeployment.Name, s.testConfig.Namespace, 0)

	// Wait for nodes to be scaled down
	err := wait.PollUntilContextTimeout(s.ctx, PollInterval, TestTimeout, true, func(context.Context) (bool, error) {
		nodes, err := s.getReadyNodes(map[string]string{NodePoolLabel: s.testConfig.NodePool.Name})
		if err != nil {
			return false, err
		}
		return len(nodes) == 0, nil
	})
	s.ensureAllNodeClaimDeleted()
	require.NoError(s.t, err, "Nodes should be scaled down when not needed")
	s.t.Log("nodes scale down successfully")
}

func (s *E2ETestSuite) TestStaticCapacity() {
	s.t.Run("StaticCapacity", func(t *testing.T) {
		t.Log("Start StaticCapacity testing")

		staticPoolName := s.testConfig.StaticCapacityTest.NodePoolName
		if err := s.deleteClusterScopedByName(staticPoolName, func() client.Object {
			return &karpenterv1.NodePool{}
		}); err != nil && !apierrors.IsNotFound(err) {
			require.NoError(t, err, "failed to clean up static nodepool before test")
		}

		staticInstanceTypes := s.testConfig.StaticCapacityTest.InstanceTypes
		if len(staticInstanceTypes) == 0 {
			staticInstanceTypes = s.testConfig.NodePool.InstanceTypes
		}
		t.Logf("StaticCapacity config: nodePool=%s initialReplicas=%d scaledReplicas=%d instanceTypes=%v",
			staticPoolName,
			s.testConfig.StaticCapacityTest.InitialReplicas,
			s.testConfig.StaticCapacityTest.ScaledReplicas,
			staticInstanceTypes)

		staticPool := staticKarpenterNodePool(s.testConfig)
		t.Logf("Creating static NodePool %s with replicas=%d",
			staticPoolName, s.testConfig.StaticCapacityTest.InitialReplicas)
		require.NoError(t, s.ctrlClient.Create(s.ctx, staticPool), "failed to create static nodepool")
		defer func() {
			t.Logf("Cleaning up static NodePool %s", staticPoolName)
			if err := s.deleteClusterScopedByName(staticPoolName, func() client.Object {
				return &karpenterv1.NodePool{}
			}); err != nil && !apierrors.IsNotFound(err) {
				s.t.Logf("Error deleting static NodePool: %v", err)
			}
			labels := client.MatchingLabels(map[string]string{NodePoolLabel: staticPoolName})
			if err := wait.PollUntilContextTimeout(s.ctx, PollInterval, TestTimeout, true,
				func(context.Context) (bool, error) {
					var nodeClaimList karpenterv1.NodeClaimList
					if err := s.ctrlClient.List(s.ctx, &nodeClaimList, labels); err != nil {
						return false, err
					}
					return len(nodeClaimList.Items) == 0, nil
				}); err != nil {
				s.t.Logf("Error waiting for static NodeClaims cleanup: %v", err)
			}
		}()

		waitForStaticCounts := func(expected int64) {
			labels := client.MatchingLabels(map[string]string{NodePoolLabel: staticPoolName})
			t.Logf("Waiting for static NodePool %s to converge to replicas=%d", staticPoolName, expected)
			require.NoError(t, wait.PollUntilContextTimeout(s.ctx, PollInterval, NodeProvisionTimeout, true,
				func(context.Context) (bool, error) {
					nodes, err := s.getReadyNodes(labels)
					if err != nil {
						return false, err
					}
					if int64(len(nodes)) != expected {
						s.t.Logf("static pool ready nodes=%d expected=%d", len(nodes), expected)
						return false, nil
					}

					var nodeClaimList karpenterv1.NodeClaimList
					if err := s.ctrlClient.List(s.ctx, &nodeClaimList, labels); err != nil {
						return false, err
					}
					if int64(len(nodeClaimList.Items)) != expected {
						s.t.Logf("static pool nodeclaims=%d expected=%d", len(nodeClaimList.Items), expected)
						return false, nil
					}

					for _, nodeClaim := range nodeClaimList.Items {
						initialized := nodeClaim.StatusConditions().Get(karpenterv1.ConditionTypeInitialized)
						if !initialized.IsTrue() {
							registered := nodeClaim.StatusConditions().Get(karpenterv1.ConditionTypeRegistered)
							s.t.Logf(
								"static NodeClaim %s not initialized yet (initialized=%s reason=%s message=%s registered=%s/%s)",
								nodeClaim.Name,
								initialized.Status,
								initialized.Reason,
								initialized.Message,
								registered.Status,
								registered.Reason,
							)
							return false, nil
						}
						readyCond, found := lo.Find(nodeClaim.Status.Conditions, func(c status.Condition) bool {
							return c.Type == ReadyConditionType
						})
						if !found || string(readyCond.Status) != TrueConditionStatus {
							s.t.Logf("static NodeClaim %s not ready yet (status=%s reason=%s message=%s)",
								nodeClaim.Name, readyCond.Status, readyCond.Reason, readyCond.Message)
							return false, nil
						}
					}
					return true, nil
				}), "static capacity should converge to the expected replica count")
			t.Logf("Static NodePool %s converged to replicas=%d", staticPoolName, expected)
		}

		t.Log("Validating initial static replica count")
		waitForStaticCounts(s.testConfig.StaticCapacityTest.InitialReplicas)

		if s.testConfig.StaticCapacityTest.ScaledReplicas > s.testConfig.StaticCapacityTest.InitialReplicas {
			current := &karpenterv1.NodePool{}
			require.NoError(t, s.ctrlClient.Get(s.ctx, client.ObjectKey{Name: staticPoolName}, current),
				"failed to get static nodepool before scaling")
			t.Logf("Scaling static NodePool %s from replicas=%d to replicas=%d",
				staticPoolName,
				lo.FromPtr(current.Spec.Replicas),
				s.testConfig.StaticCapacityTest.ScaledReplicas)
			current.Spec.Replicas = lo.ToPtr(s.testConfig.StaticCapacityTest.ScaledReplicas)
			require.NoError(t, s.ctrlClient.Update(s.ctx, current), "failed to scale static nodepool")
			waitForStaticCounts(s.testConfig.StaticCapacityTest.ScaledReplicas)
		}
	})
}

func (s *E2ETestSuite) verifyScaleup(node *corev1.Node, _ any) bool {
	instance, err := s.getInstance(node)
	require.NoError(s.t, err, "Should be able to get instance details")
	require.Equal(s.t, "VM.Standard2.4", *instance.Shape,
		"KPO should provision node with lowest cost")
	require.Equal(s.t, s.testConfig.OCINodeClass.NodeCompartmentID, *instance.CompartmentId,
		"the CompartmentId should match with expected CompartmentId")
	require.Equal(s.t, s.testConfig.OCINodeClass.ImageId,
		*instance.SourceDetails.(ocicore.InstanceSourceViaImageDetails).ImageId,
		"ImageId should match with expected ImageId")
	require.Equal(s.t, s.testConfig.OCINodeClass.SshPubKey, instance.Metadata["ssh_authorized_keys"],
		"SshAuthorizedKeys should match with expected SshAuthorizedKeys")
	for key, expectedValue := range s.testConfig.OCINodeClass.Metadata {
		actualValue, ok := instance.Metadata[key]
		s.t.Logf("checking metadatam, key=%s, ok=%t, instance=%s", key, ok, *instance.Id)
		require.True(s.t, ok, "metadata should be set to compute metadata")
		require.Equal(s.t, expectedValue, actualValue, "metadata should be equal to compute metadata")
	}
	// Default FreeFrom tags
	expectedFreeFromTags := s.testConfig.OCINodeClass.FreeformTags
	expectedFreeFromTags[instancepkg.NodePoolOciFreeFormTagKey] = s.testConfig.NodePool.Name
	expectedFreeFromTags[instancepkg.NodeClassOciFreeFormTagKey] = s.testConfig.OCINodeClass.Name

	for key, expectedValue := range expectedFreeFromTags {
		actualValue, ok := instance.FreeformTags[key]
		s.t.Logf("checking FreeformTags, key=%s, ok=%t, instance=%s", key, ok, *instance.Id)
		require.True(s.t, ok, "FreeformTags key should exist in instance FreeformTags")
		require.Equal(s.t, expectedValue, actualValue, "FreeformTags value should match for key %s", key)
	}

	for ns, expectedTagMap := range s.testConfig.OCINodeClass.DefinedTags {
		actualTagMap, ok := instance.DefinedTags[ns]
		require.True(s.t, ok, "DefinedTags namespace %s should exist in instance DefinedTags", ns)
		for innerKey, expectedValue := range expectedTagMap {
			actualValue, ok := actualTagMap[innerKey]
			s.t.Logf("checking DefinedTags, namespace=%s, key=%s, ok=%t, instance=%s", ns, innerKey, ok, *instance.Id)
			require.True(s.t, ok, "DefinedTags key %s in namespace %s should exist", innerKey, ns)
			require.Equal(s.t, expectedValue, actualValue, "DefinedTags value should match for namespace %s key %s",
				ns, innerKey)
		}
	}
	bvAttachment, err := s.getBootVolumeAttachment(node)
	require.NoError(s.t, err, "Should not be any error to fetch bootVolume attachment")
	require.Equal(s.t,
		s.testConfig.OCINodeClass.PVEncryptionInTransit, *bvAttachment.IsPvEncryptionInTransitEnabled,
		"IsPvEncryptionInTransitEnabled should match with expected IsPvEncryptionInTransitEnabled")
	bootVolume, err := s.getBootVolume(*bvAttachment)
	require.NoError(s.t, err, "Should not be any error to fetch bootVolume")
	require.Equal(s.t, s.testConfig.OCINodeClass.BootVolumeSizeInGB, *bootVolume.SizeInGBs,
		"BootVolume SizeInGBs should match with expected BootVolume SizeInGBs")
	require.Equal(s.t, s.testConfig.OCINodeClass.KmsKey, *bootVolume.KmsKeyId,
		"KmsKey should match with expected KmsKey")
	subnetId, nsgIds, pVnic, err := s.getVnicSubnetAndNSGs(s.testConfig.OCINodeClass.NodeCompartmentID, *instance.Id)
	if err != nil {
		return false
	}
	require.Equal(s.t, s.testConfig.OCINodeClass.SubnetID, subnetId,
		"KmsKey should match with expected KmsKey")
	require.Equal(s.t, s.testConfig.OCINodeClass.Nsgs[0], nsgIds[0],
		"NsgId should match with expected NsgId")
	if s.testConfig.OCINodeClass.PrimaryVnicDisplayName != nil {
		require.Equal(s.t, s.testConfig.OCINodeClass.PrimaryVnicDisplayName, pVnic.DisplayName,
			"Primary Vnic DisplayName should match with expected DisplayName")
	}
	if s.testConfig.OCINodeClass.PrimaryVnicSkipSourceDestCheck != nil {
		require.Equal(s.t, s.testConfig.OCINodeClass.PrimaryVnicSkipSourceDestCheck, pVnic.SkipSourceDestCheck,
			"Primary Vnic SkipSourceDestCheck should match with expected SkipSourceDestCheck")
	}

	if s.testConfig.OciVcnIpNative {
		s.assertNpnAndSecondVnics(instance)
	}
	kubeletConfig, err := s.getKubeletConfig(node.Name)
	require.NoError(s.t, err, "Should not be any error to fetch KubeletConfig")

	expectedMaxPods := s.testConfig.OCINodeClass.KubeletConfig.MaxPods
	if s.testConfig.OciVcnIpNative && len(s.testConfig.OCINodeClass.SecondVnicConfigs) > 0 {
		// Max expected pod is the min of maxPods config in kubelet config and max allowed IP for NPN
		maxAllowedIp := int32(len(s.testConfig.OCINodeClass.SecondVnicConfigs) * 16)
		expectedMaxPods = min(expectedMaxPods, maxAllowedIp)
	}

	require.Equal(s.t, expectedMaxPods, kubeletConfig.KubeletConfig.MaxPods,
		"MaxPods should match with expected MaxPods in KubeletConfig")
	require.Equal(s.t, s.testConfig.OCINodeClass.KubeletConfig.PodsPerCore, kubeletConfig.KubeletConfig.PodsPerCore,
		"PodsPerCore should match with expected PodsPerCore in KubeletConfig")
	return true
}

func (s *E2ETestSuite) checkPodsReady(labelValue string, count int) error {
	err := wait.PollUntilContextTimeout(s.ctx, PollInterval, PodScheduleTimeout, true,
		func(context.Context) (bool, error) {
			var podList corev1.PodList
			labelSelector := client.MatchingLabels(map[string]string{"app": labelValue})
			if inerr := s.ctrlClient.List(s.ctx, &podList,
				client.InNamespace(s.testConfig.Namespace), labelSelector); inerr != nil {
				return false, inerr
			}

			runningCount := 0
			for _, pod := range podList.Items {
				if pod.Status.Phase == corev1.PodRunning {
					runningCount++
				}
			}
			return runningCount == count, nil
		})
	return err
}

func (s *E2ETestSuite) assertNpnAndSecondVnics(instance *ocicore.Instance) {
	npnObj, err := s.getNpnObjectForInstance(*instance.Id)
	require.NoError(s.t, err, "unable to get npn object")
	require.Equal(s.t, ocidSuffix(*instance.Id), npnObj.Name)

	secondVnicMap := s.getSecondVnicSubnetAndNSGs(s.testConfig.OCINodeClass.NodeCompartmentID, *instance.Id)
	s.t.Logf("secondVnicDetails %v", secondVnicMap)
	for index, value := range s.testConfig.OCINodeClass.SecondVnicConfigs {
		svnicDetails, ok := secondVnicMap[value.VnicDisplayname]
		require.True(s.t, ok, "SecondVnic should be created")

		require.Equal(s.t, value.VnicDisplayname, *svnicDetails.vnic.DisplayName,
			"SecondVnic VnicDisplayName should match with expected VnicDisplayName")
		require.Equal(s.t, value.SubnetId, *svnicDetails.vnicAttachment.SubnetId,
			"SecondVnic Subnet should match with expected Subnet")
		require.Equal(s.t, value.Nsgs[0], svnicDetails.vnic.NsgIds[0],
			"SecondVnic NsgId should match with expected NsgId")
		require.Equal(s.t, value.SkipSourceDestCheck, *svnicDetails.vnic.SkipSourceDestCheck,
			"SecondVnic SkipSourceDestCheck should match with expected SkipSourceDestCheck")

		require.Equal(s.t, value.IpCount, *npnObj.Spec.SecondaryVnics[index].CreateVnicDetails.IpCount,
			"SecondVnic IpCount should match with expected IpCount")
	}
}

func (s *E2ETestSuite) verifyImageId(node *corev1.Node, expected any) bool {
	actual, err := s.getOCIInstanceImageId(node)
	require.NoError(s.t, err, "there should not be error getting instance imageId")
	s.t.Logf("Actual ImageId is %s and expected ImageId is %s", actual, expected)
	return actual == expected
}

func (s *E2ETestSuite) verifyKmsKeyId(node *corev1.Node, expected any) bool {
	actual, err := s.getOCIInstanceKmsKeyId(node)
	require.NoError(s.t, err, "there should not be error getting instance KmsKeyId")
	s.t.Logf("Actual KmsKeyId is %s and expected KmsKeyId is %s", actual, expected)
	return actual == expected
}

func (s *E2ETestSuite) verifyPvEncryptionInTransit(node *corev1.Node, expected any) bool {
	bvAttachment, err := s.getBootVolumeAttachment(node)
	require.NoError(s.t, err, "there should not be error getting instance BootVolumeAttachment")
	s.t.Logf("Actual IsPvEncryptionInTransitEnabled is %t and expected IsPvEncryptionInTransitEnabled is %t",
		*bvAttachment.IsPvEncryptionInTransitEnabled, expected)
	return *bvAttachment.IsPvEncryptionInTransitEnabled == expected
}

func (s *E2ETestSuite) verifyBootVolumeSize(node *corev1.Node, expected any) bool {
	bvAttachment, err := s.getBootVolumeAttachment(node)
	require.NoError(s.t, err, "there should not be error getting instance BootVolumeAttachment")
	bootVolume, err := s.getBootVolume(*bvAttachment)
	require.NoError(s.t, err, "there should not be error getting instance getBootVolume")
	s.t.Logf("Actual BootVolumeSize is %d and expected IsPvEncryptionInTransitEnabled is %d",
		*bootVolume.SizeInGBs, expected)
	return *bootVolume.SizeInGBs == expected
}

func (s *E2ETestSuite) verifyPrimaryVnicSubnet(node *corev1.Node, expected any) bool {
	instanceId := node.Spec.ProviderID
	actualSubnetId, _, _, err := s.getVnicSubnetAndNSGs(s.testConfig.OCINodeClass.NodeCompartmentID, instanceId)
	if err != nil {
		return false
	}
	s.t.Logf("Actual Subnet is %s and expected Subnet is %s", actualSubnetId, expected)
	return actualSubnetId == expected
}

func (s *E2ETestSuite) verifyPrimaryVnicNsg(node *corev1.Node, expected any) bool {
	instanceId := node.Spec.ProviderID
	_, actualNsgs, _, err := s.getVnicSubnetAndNSGs(s.testConfig.OCINodeClass.NodeCompartmentID, instanceId)
	if err != nil {
		return false
	}
	s.t.Logf("Actual Nsg is %v and expected Nsg is %v", actualNsgs, expected)
	return lo.ElementsMatch(actualNsgs, expected.([]string))
}

func (s *E2ETestSuite) verifyInstanceShape(node *corev1.Node, expectedShape any) bool {
	instance, err := s.getInstance(node)
	require.NoError(s.t, err, "Should be able to get instance details")
	s.t.Logf("InstanceShape is %s, expected shape is %s", *instance.Shape, expectedShape)
	return expectedShape == *instance.Shape
}

func (s *E2ETestSuite) verifyInstanceCPUManufacturer(node *corev1.Node, expected any) bool {
	manufacturer := expected.(string)
	if node.Labels[ociv1beta1.OciInstanceCPUManufacturer] != manufacturer {
		return false
	}
	instance, err := s.getInstance(node)
	if err != nil {
		s.t.Logf("GetInstance failed for node %s: %v", node.Name, err)
		return false
	}
	if instance.ShapeConfig == nil || instance.ShapeConfig.ProcessorDescription == nil {
		s.t.Logf("OCI instance for node %s has no processor description", node.Name)
		return false
	}
	description := *instance.ShapeConfig.ProcessorDescription
	s.t.Logf("OCI shape %s CPU description is %q, expected %s", lo.FromPtr(instance.Shape), description, manufacturer)
	matches, err := regexp.MatchString(`(?i)\b`+regexp.QuoteMeta(manufacturer)+`\b`, description)
	return err == nil && matches
}

func (s *E2ETestSuite) verifyGPUShape(node *corev1.Node, _ any) bool {
	instance, err := s.getInstance(node)
	require.NoError(s.t, err, "Should be able to get instance details")
	s.t.Logf("InstanceShape is %s, expected shape is GPU", *instance.Shape)
	return strings.Contains(strings.ToUpper(*instance.Shape), "GPU")
}

func (s *E2ETestSuite) verifyBareMetalShape(node *corev1.Node, _ any) bool {
	instance, err := s.getInstance(node)
	require.NoError(s.t, err, "Should be able to get instance details")
	s.t.Logf("InstanceShape is %s, expected shape is BM", *instance.Shape)
	return instancetype.IsBmShape(*instance.Shape)
}

func (s *E2ETestSuite) verifyDenseIOShape(node *corev1.Node, _ any) bool {
	instance, err := s.getInstance(node)
	require.NoError(s.t, err, "Should be able to get instance details")
	s.t.Logf("InstanceShape is %s, expected shape is DENSEIO", *instance.Shape)
	return strings.Contains(strings.ToUpper(*instance.Shape), "DENSEIO")
}

func (s *E2ETestSuite) verifyFlexShape(node *corev1.Node, _ any) bool {
	instance, err := s.getInstance(node)
	require.NoError(s.t, err, "Should be able to get instance details")
	s.t.Logf("InstanceShape is %s, expected shape is FLEX", *instance.Shape)
	return strings.Contains(strings.ToUpper(*instance.Shape), "FLEX")
}

func (s *E2ETestSuite) verifySecondaryVnicUpdate(node *corev1.Node, expected any) bool {
	instance, err := s.getInstance(node)
	require.NoError(s.t, err, "Should be able to get instance details")
	instanceId := *instance.Id
	compartmentId := s.testConfig.OCINodeClass.NodeCompartmentID
	secondaryVnicDetails := s.getSecondVnicSubnetAndNSGs(compartmentId, instanceId)
	s.t.Logf("Instance should have 1 secondary vnics, actual secondary vnic size is %d", len(secondaryVnicDetails))
	if len(secondaryVnicDetails) < 1 {
		return false
	}

	for _, v := range secondaryVnicDetails {
		expectedMap := expected.(map[string]any)
		expectedSubnet := expectedMap["subnet"].(string)
		expectedNSGs := expectedMap["nsgs"].([]string)

		s.t.Logf("Actual subnet is %v and expected subnet is %v", *v.vnicAttachment.SubnetId, expectedSubnet)
		subnetEqual := expectedSubnet == *v.vnicAttachment.SubnetId
		if !subnetEqual {
			return false
		}

		s.t.Logf("Actual Nsg is %v and expected Nsg is %v", v.vnic.NsgIds, expectedNSGs)
		nsgEqual := lo.ElementsMatch(v.vnic.NsgIds, expectedNSGs)
		if !nsgEqual {
			return false
		}
	}
	return true
}

func (s *E2ETestSuite) verifyAddedSecondaryVnic(node *corev1.Node, _ any) bool {
	instance, err := s.getInstance(node)
	require.NoError(s.t, err, "Should be able to get instance details")
	instanceId := *instance.Id
	compartmentId := s.testConfig.OCINodeClass.NodeCompartmentID
	secondaryVnicDetails := s.getSecondVnicSubnetAndNSGs(compartmentId, instanceId)
	s.t.Logf("Secondary VNIC details: %v", secondaryVnicDetails)
	return len(secondaryVnicDetails) == 2
}

func (s *E2ETestSuite) verifyShapeConfig(node *corev1.Node, expected any) bool {
	instance, err := s.getInstance(node)
	require.NoError(s.t, err, "Should be able to get instance details")

	sc := instance.ShapeConfig
	require.NotNil(s.t, sc, "ShapeConfig should not be nil")

	expectedStr, ok := expected.(string)
	if !ok {
		s.t.Logf("Expected must be a string, got %T", expected)
		return false
	}

	shape := *instance.Shape

	ocpuStr := fmt.Sprintf("%.0fo", *sc.Ocpus)
	memoryStr := fmt.Sprintf("%.0fg", *sc.MemoryInGBs)

	baselineEnum := sc.BaselineOcpuUtilization
	baselineStr := string(baselineEnum)
	if strings.HasPrefix(baselineStr, "BASELINE_") {
		baselineStr = strings.TrimPrefix(baselineStr, "BASELINE_") + "b"
	} else {
		return false
	}
	constructed := shape + "." + ocpuStr + "." + memoryStr + "." + baselineStr
	s.t.Logf("Constructed ShapeConfig string: %s; Expected: %s", constructed, expectedStr)

	return constructed == expectedStr
}

func (s *E2ETestSuite) verifyCapacityReservation(node *corev1.Node, expected any) bool {
	expectedRes := expected.(capacityReservationExpectedResult)
	instance, err := s.getInstance(node)
	require.NoError(s.t, err, "Should be able to get instance details")
	if instance.CapacityReservationId != nil {
		s.t.Logf("Capacity Reservation Actual %s; Expected: %s, instanceShape Actual %s; Expected: %s",
			*instance.CapacityReservationId, expectedRes.capacityReservationId, *instance.Shape, expectedRes.shape)
		return (expectedRes.capacityReservationId == *instance.CapacityReservationId) &&
			(expectedRes.shape == *instance.Shape)
	} else {
		return false
	}
}

func (s *E2ETestSuite) verifyComputeCluster(node *corev1.Node, expected any) bool {
	instance, err := s.getInstance(node)
	require.NoError(s.t, err, "Should be able to get instance details")
	instanceListRequest := ocicore.ListInstancesRequest{
		CompartmentId:    instance.CompartmentId,
		ComputeClusterId: common.String(expected.(string)),
		LifecycleState:   ocicore.InstanceLifecycleStateRunning,
	}
	listResp, err := s.computeClient.ListInstances(s.ctx, instanceListRequest)
	require.NoError(s.t, err, "Should be able to list instance with compute cluster")
	s.t.Logf("list instance with compute cluster, Actual count %d; Expected count: %d", len(listResp.Items), 1)
	found := false
	for _, item := range listResp.Items {
		if *item.Id == *instance.Id {
			found = true
		}
	}
	return found
}

func (s *E2ETestSuite) waitAndVerifyNodes(verifyFn func(*corev1.Node, any) bool, expected any) error {
	return wait.PollUntilContextTimeout(s.ctx, PollInterval, NodeProvisionTimeout,
		true, func(context.Context) (bool, error) {
			nodes, err := s.getReadyNodes(map[string]string{NodePoolLabel: s.testConfig.NodePool.Name})
			if err != nil {
				s.t.Logf("Error getting nodes: %v", err)
				return false, err
			}

			// Verify each node using the provided verification function
			var verifiedNodes []corev1.Node
			for _, node := range nodes {
				if verifyFn(&node, expected) {
					verifiedNodes = append(verifiedNodes, node)
				}
			}
			return len(nodes) > 0 && len(verifiedNodes) == len(nodes), nil
		})
}

// getInstancePrimaryVnicOCID finds the OCID of the primary VNIC for the instance.
func (s *E2ETestSuite) getVnicSubnetAndNSGs(compartmentId,
	instanceId string) (string, []string, *ocicore.GetVnicResponse, error) {
	listVnicsReq := ocicore.ListVnicAttachmentsRequest{
		CompartmentId: &compartmentId,
		InstanceId:    &instanceId,
	}
	vnicResp, err := s.computeClient.ListVnicAttachments(s.ctx, listVnicsReq)
	require.NoError(s.t, err, "unable to ListVnicAttachments")
	for _, vnicAttachment := range vnicResp.Items {
		var vnic ocicore.GetVnicResponse
		vnic, err = s.networkClient.GetVnic(s.ctx, ocicore.GetVnicRequest{
			VnicId: vnicAttachment.VnicId,
		})
		if err != nil {
			return "", nil, nil, err
		}
		if vnic.IsPrimary != nil && *vnic.IsPrimary && vnic.Vnic.Id != nil {
			return *vnic.SubnetId, vnic.NsgIds, &vnic, nil
		}
	}
	return "", nil, nil, nil
}

// getSecondVnicSubnetAndNSGs finds second VNICs for the instance.
func (s *E2ETestSuite) getSecondVnicSubnetAndNSGs(compartmentId, instanceId string) map[string]secondVnicDetails {
	listVnicsReq := ocicore.ListVnicAttachmentsRequest{
		CompartmentId: &compartmentId,
		InstanceId:    &instanceId,
	}

	vnicResp, err := s.computeClient.ListVnicAttachments(s.ctx, listVnicsReq)
	require.NoError(s.t, err, "unable to ListVnicAttachments")

	secondVnicMap := make(map[string]secondVnicDetails)
	for _, vnicAttachment := range vnicResp.Items {
		if vnicAttachment.LifecycleState == ocicore.VnicAttachmentLifecycleStateAttached &&
			vnicAttachment.VnicId != nil {
			var vnic ocicore.GetVnicResponse
			vnic, err = s.networkClient.GetVnic(s.ctx, ocicore.GetVnicRequest{
				VnicId: vnicAttachment.VnicId,
			})
			require.NoError(s.t, err, "unable to get vnic")

			attachementDisplayName := ""
			if vnicAttachment.DisplayName != nil {
				attachementDisplayName = *vnicAttachment.DisplayName
			}
			vnicDisplayName := ""
			if vnic.DisplayName != nil {
				vnicDisplayName = *vnic.DisplayName
			}
			vnicIsPrimary := ""
			if vnic.IsPrimary != nil {
				vnicIsPrimary = strconv.FormatBool(*vnic.IsPrimary)
			}
			s.t.Logf("VnicAttachment displayName %s, Vnic displayName %s, IsPrimary %s",
				attachementDisplayName, vnicDisplayName, vnicIsPrimary)

			if (vnic.IsPrimary == nil || !*vnic.IsPrimary) && vnic.Vnic.Id != nil {
				secondVnicMap[*vnic.DisplayName] = secondVnicDetails{
					vnicAttachment: vnicAttachment,
					vnic:           vnic.Vnic,
				}
			}
		}
	}
	return secondVnicMap
}

func (s *E2ETestSuite) getOCIInstanceImageId(node *corev1.Node) (string, error) {
	instance, err := s.getInstance(node)
	if err != nil {
		return "", err
	}

	details := instance.SourceDetails.(ocicore.InstanceSourceViaImageDetails)
	return *details.ImageId, nil
}

func (s *E2ETestSuite) getInstance(node *corev1.Node) (*ocicore.Instance, error) {
	instanceOCID := node.Spec.ProviderID
	getReq := ocicore.GetInstanceRequest{
		InstanceId: &instanceOCID,
	}
	getResp, err := s.computeClient.GetInstance(s.ctx, getReq)
	if err != nil {
		return nil, err
	}
	return &getResp.Instance, nil
}

func (s *E2ETestSuite) getOCIInstanceKmsKeyId(node *corev1.Node) (string, error) {
	bvAttachment, err := s.getBootVolumeAttachment(node)
	if err != nil {
		return "", nil
	}
	bootVolume, err := s.getBootVolume(*bvAttachment)
	if err != nil {
		return "", err
	}
	return *bootVolume.KmsKeyId, nil
}

func (s *E2ETestSuite) getBootVolumeAttachment(node *corev1.Node) (*ocicore.BootVolumeAttachment, error) {
	instance, err := s.getInstance(node)
	if err != nil {
		return nil, err
	}

	listBvaResp, err := s.computeClient.ListBootVolumeAttachments(s.ctx, ocicore.ListBootVolumeAttachmentsRequest{
		CompartmentId:      instance.CompartmentId,
		InstanceId:         instance.Id,
		AvailabilityDomain: instance.AvailabilityDomain,
	})
	if err != nil {
		return nil, err
	}
	return &listBvaResp.Items[0], nil
}

func (s *E2ETestSuite) getBootVolume(bvAttachment ocicore.BootVolumeAttachment) (*ocicore.BootVolume, error) {
	bootVolumeResp, err := s.blockStorageClient.GetBootVolume(s.ctx, ocicore.GetBootVolumeRequest{
		BootVolumeId: bvAttachment.BootVolumeId,
	})
	if err != nil {
		return nil, err
	}
	return &bootVolumeResp.BootVolume, nil
}

func (s *E2ETestSuite) GetOciNodeClass(name string) (*ociv1beta1.OCINodeClass, error) {
	nodeClass := &ociv1beta1.OCINodeClass{}
	err := s.ctrlClient.Get(
		s.ctx,
		client.ObjectKey{Name: name},
		nodeClass,
	)
	if err != nil {
		return nil, err
	}
	return nodeClass, nil
}

// patchOCINodeClass loads the OCINodeClass and applies the provided mutate function, then patches it.
func (s *E2ETestSuite) patchOCINodeClass(mutate func(*ociv1beta1.OCINodeClass)) error {
	nodeClass, err := s.GetOciNodeClass(s.testConfig.OCINodeClass.Name)
	require.NoError(s.t, err, "should be able to get nodeclass")
	patched := nodeClass.DeepCopy()
	mutate(patched)
	return s.ctrlClient.Patch(
		s.ctx, patched, client.MergeFrom(nodeClass),
	)
}

func (s *E2ETestSuite) getReadyNodes(labels client.MatchingLabels) ([]corev1.Node, error) {
	var nodeList corev1.NodeList
	if err := s.ctrlClient.List(s.ctx, &nodeList, labels); err != nil {
		return nil, err
	}
	var readyNodes []corev1.Node
	for _, node := range nodeList.Items {
		for _, cond := range node.Status.Conditions {
			if cond.Type == corev1.NodeReady && cond.Status == corev1.ConditionTrue {
				readyNodes = append(readyNodes, node)
				break
			}
		}
	}
	return readyNodes, nil
}

func loadE2ETestConfig(configPath string) (*KarpenterE2ETestConfig, error) {
	configFile, err := os.Open(configPath)
	if err != nil {
		return nil, err
	}

	data, err := io.ReadAll(configFile)

	if err != nil {
		return nil, fmt.Errorf("failed to read config file: %w", err)
	}

	var config KarpenterE2ETestConfig
	if err := json.Unmarshal(data, &config); err != nil {
		return nil, fmt.Errorf("failed to unmarshal config: %w", err)
	}

	return &config, nil
}

// PatchNodePoolRequirement removes requirements with keys in deleteKeys and adds new requirements from addReqs.
// addReqs is a map where key is the NodeSelector key and value is the slice of values (using In operator).
// Returns error on failure.
func (s *E2ETestSuite) PatchNodePoolRequirements(nodePool *karpenterv1.NodePool,
	deleteKeys []string, addReqs map[string][]string) error {
	// Deep copy for patch target
	patched := nodePool.DeepCopy()

	// Remove any requirement with keys in deleteKeys
	patched.Spec.Template.Spec.Requirements = lo.Filter(
		patched.Spec.Template.Spec.Requirements,
		func(r karpenterv1.NodeSelectorRequirementWithMinValues, _ int) bool {
			for _, dk := range deleteKeys {
				if r.Key == dk {
					return false
				}
			}
			return true
		})

	// Add new requirements from addReqs
	for addKey, values := range addReqs {
		if len(values) == 0 {
			continue
		}
		newReq := karpenterv1.NodeSelectorRequirementWithMinValues{
			Key:       addKey,
			Operator:  corev1.NodeSelectorOpIn,
			Values:    values,
			MinValues: nil,
		}
		patched.Spec.Template.Spec.Requirements = append(patched.Spec.Template.Spec.Requirements, newReq)
	}

	// Patch over the original
	return s.ctrlClient.Patch(s.ctx, patched, client.MergeFrom(nodePool))
}

func (s *E2ETestSuite) ensureDeploymentReplicas(name, namespace string, replicas int32) {
	deployment := &appsv1.Deployment{}

	// Get the current deployment
	err := s.ctrlClient.Get(s.ctx, client.ObjectKey{Name: name, Namespace: namespace}, deployment)
	require.NoError(s.t, err, "unable to get deployment")

	if *deployment.Spec.Replicas == replicas {
		return
	}
	// Update the replicas
	deployment.Spec.Replicas = &replicas
	err = s.ctrlClient.Update(s.ctx, deployment)
	require.NoError(s.t, err, "unable to scale deployment")
}

func (s *E2ETestSuite) getNpnObjectForInstance(instanceId string) (*npnv1beta1.NativePodNetwork, error) {
	npnObj := &npnv1beta1.NativePodNetwork{}
	npnName := ocidSuffix(instanceId)

	err := s.ctrlClient.Get(s.ctx, client.ObjectKey{Name: npnName}, npnObj)
	if err != nil {
		return nil, err
	}

	return npnObj, nil
}

func (s *E2ETestSuite) verifyOciNodeClassStatusConditions(nodeClass *ociv1beta1.OCINodeClass,
	expectedConditions ociv1beta1.OCINodeClassStatus) {
	// Verify actual conditions match expected
	for _, actualCondition := range nodeClass.Status.Conditions {
		found := false
		for _, expectedCondition := range expectedConditions.Conditions {
			if actualCondition.Type == expectedCondition.Type {
				require.Equal(s.t, expectedCondition.Status, actualCondition.Status,
					"Condition %s status should match", expectedCondition.Type)
				require.Equal(s.t, expectedCondition.Reason, actualCondition.Reason,
					"Condition %s reason should match", expectedCondition.Type)
				s.t.Logf("expected condition type %s, status: %s, reason: %s; actual condition type %s, "+
					"status: %s, reason: %s", expectedCondition.Type, expectedCondition.Status,
					expectedCondition.Reason, actualCondition.Type, actualCondition.Status, actualCondition.Reason)
				found = true
				break
			}
		}
		require.Truef(s.t, found, "Expected condition %s not found in actual conditions", actualCondition.Type)
	}

	// Verify all expected conditions are present
	for _, expectedCondition := range expectedConditions.Conditions {
		found := false
		for _, actualCondition := range nodeClass.Status.Conditions {
			if actualCondition.Type == expectedCondition.Type {
				found = true
				break
			}
		}
		require.Truef(s.t, found, "Expected condition %s not present", expectedCondition.Type)
	}
}

func (s *E2ETestSuite) getKubeletConfig(nodeName string) (*NodeResponse, error) {
	fullUrl := fmt.Sprintf("%s/api/v1/nodes/%s/proxy/configz", s.clusterApiHost, nodeName)
	s.t.Logf("Kubelet Confg Query URL = %s", fullUrl)

	resp, err := s.httpClient.Get(fullUrl)
	if err != nil {
		return nil, err
	}

	defer func() {
		err := resp.Body.Close()
		if err != nil {
			fmt.Printf("Error %s", err.Error())
		}
	}()

	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	var kubeletConfig NodeResponse
	if err := json.Unmarshal(b, &kubeletConfig); err != nil {
		return nil, err
	}

	return &kubeletConfig, nil
}

func createShapeConfig(shapeConfig []ociv1beta1.ShapeConfig) []*ociv1beta1.ShapeConfig {
	shapeConfigsPtr := make([]*ociv1beta1.ShapeConfig, len(shapeConfig))
	for i, cfg := range shapeConfig {
		cfgCopy := cfg
		shapeConfigsPtr[i] = &cfgCopy
	}
	return shapeConfigsPtr
}

func (s *E2ETestSuite) verifyOciNodeClassStatusNetwork(nodeClass *ociv1beta1.OCINodeClass,
	nsgName, nsgId, subnetName, subnetId string) {
	require.NotNil(s.t, nodeClass.Status.Network, "Network status should be populated")
	require.NotNil(s.t, nodeClass.Status.Network.PrimaryVnic, "PrimaryVnic should be populated")

	pv := nodeClass.Status.Network.PrimaryVnic
	require.Equal(s.t, subnetId, pv.Subnet.SubnetId, "Subnet ID should match expected")
	require.Equal(s.t, subnetName, pv.Subnet.DisplayName, "Subnet name should match expected")

	require.Len(s.t, pv.NetworkSecurityGroups, 1, "Should have exactly one NSG")
	nsg := pv.NetworkSecurityGroups[0]
	require.Equal(s.t, nsgId, nsg.NetworkSecurityGroupId, "NSG ID should match expected")
	require.Equal(s.t, nsgName, nsg.DisplayName, "NSG name should match expected")
}

func (s *E2ETestSuite) verifyOciNodeClassStatusVolume(nodeClass *ociv1beta1.OCINodeClass, kmsKey, kmsKeyName string) {
	require.NotNil(s.t, nodeClass.Status.Volume, "Volume status should be populated")

	require.NotNil(s.t, nodeClass.Status.Volume.ImageCandidates, "Image should be populated")
	require.GreaterOrEqual(s.t, len(nodeClass.Status.Volume.ImageCandidates), 1, "Should have at least one ImageCandidate")
	require.NotNil(s.t, nodeClass.Status.Volume.KmsKeys, "KmsKey should be populated")
	require.Len(s.t, nodeClass.Status.Volume.KmsKeys, 1, "Should have exactly one Kms key")
	kms := nodeClass.Status.Volume.KmsKeys[0]
	require.Equal(s.t, kmsKey, kms.KmsKeyId, "KMS Key ID should match expected")
	require.Equal(s.t, kmsKeyName, kms.DisplayName, "KMS Key name should match expected")
	s.t.Logf("OciNodeClass Status ImageCandidates=%+v, KmsKeys=%+v",
		lo.Map(nodeClass.Status.Volume.ImageCandidates, func(ic *ociv1beta1.Image,
			_ int) ociv1beta1.Image {
			return *ic
		}), lo.Map(nodeClass.Status.Volume.KmsKeys,
			func(k *ociv1beta1.KmsKey, _ int) ociv1beta1.KmsKey { return *k }))
}

func (s *E2ETestSuite) verifyOciNodeClassStatusCapacityReservation(nodeClass *ociv1beta1.OCINodeClass,
	expected *capacityReservationExpectedResult) {
	if expected != nil {
		require.NotNil(s.t, nodeClass.Status.CapacityReservations, "CapacityReservations status should be populated")
		require.Len(s.t, nodeClass.Status.CapacityReservations, 1, "Should have exactly one CapacityReservation")
		cr := nodeClass.Status.CapacityReservations[0]
		require.Equal(s.t, expected.capacityReservationId, cr.CapacityReservationId,
			"CapacityReservation ID should match expected")
		require.Equal(s.t, expected.capacityReservationName, cr.DisplayName, "CapacityReservation name should match expected")
		require.NotNil(s.t, cr.AvailabilityDomain, "capacity reservation AD should not be nil")
		s.t.Logf("OciNodeClass Status CapacityReservation=%v", nodeClass.Status.CapacityReservations)
	} else {
		require.Nil(s.t, nodeClass.Status.CapacityReservations, "CapacityReservations status should be nil when no config")
	}
}

func (s *E2ETestSuite) verifyOciNodeClassStatusComputeCluster(nodeClass *ociv1beta1.OCINodeClass,
	computeClusterId string, computeClusterName string) {
	if computeClusterId != "" {
		require.NotNil(s.t, nodeClass.Status.ComputeCluster, "ComputeCluster status should be populated")
		cc := nodeClass.Status.ComputeCluster
		require.Equal(s.t, computeClusterId, cc.ComputeClusterId, "ComputeCluster ID should match expected")
		require.Equal(s.t, computeClusterName, cc.DisplayName, "ComputeCluster name should match expected")
		require.NotNil(s.t, cc.AvailabilityDomain, "compute cluster AD should not be nil")
		s.t.Logf("OciNodeClass Status ComputeCluster=%v", nodeClass.Status.ComputeCluster)
	} else {
		require.Nil(s.t, nodeClass.Status.ComputeCluster, "ComputeCluster status should be nil when no config")
	}

}

func (s *E2ETestSuite) verifyNodeClaim(nodePoolName string, expectedCapacityType string, imageId string) {
	labels := client.MatchingLabels(map[string]string{NodePoolLabel: nodePoolName})

	err := wait.PollUntilContextTimeout(s.ctx, PollInterval, NodeProvisionTimeout, true,
		func(context.Context) (bool, error) {
			var nodeClaimList karpenterv1.NodeClaimList
			if err := s.ctrlClient.List(s.ctx, &nodeClaimList, labels); err != nil {
				s.t.Logf("failed to list NodeClaims: %v", err)
				return false, err
			}

			if len(nodeClaimList.Items) == 0 {
				s.t.Logf("No NodeClaims yet for NodePool %s", nodePoolName)
				return false, nil
			}

			for _, nodeClaim := range nodeClaimList.Items {
				// Must be registered/initialized
				if !nodeClaim.StatusConditions().Get(karpenterv1.ConditionTypeInitialized).IsTrue() {
					s.t.Logf("NodeClaim %s not initialized/registered yet; waiting", nodeClaim.Name)
					return false, nil
				}

				// Ready must be True
				readyCond, readyFound := lo.Find(nodeClaim.Status.Conditions, func(c status.Condition) bool {
					return c.Type == ReadyConditionType
				})
				if !readyFound || string(readyCond.Status) != TrueConditionStatus {
					s.t.Logf("NodeClaim %s Ready not satisfied (found=%t, status=%s)",
						nodeClaim.Name, readyFound, string(readyCond.Status))
					return false, nil
				}

				// Drifted, if present, must be False
				driftedCond, driftedFound := lo.Find(nodeClaim.Status.Conditions, func(c status.Condition) bool {
					return c.Type == "Drifted"
				})
				if driftedFound && string(driftedCond.Status) != "False" {
					s.t.Logf("NodeClaim %s is drifted (status=%s); waiting to be False",
						nodeClaim.Name, string(driftedCond.Status))
					return false, nil
				}

				// Capacity type must match
				actualCapacityType := nodeClaim.Labels[karpenterv1.CapacityTypeLabelKey]
				if actualCapacityType != expectedCapacityType {
					s.t.Logf("NodeClaim %s capacity-type=%s; expected=%s",
						nodeClaim.Name, actualCapacityType, expectedCapacityType)
					return false, nil
				}

				// ImageID must match
				if nodeClaim.Status.ImageID != imageId {
					s.t.Logf("NodeClaim %s ImageID=%s; expected=%s",
						nodeClaim.Name, nodeClaim.Status.ImageID, imageId)
					return false, nil
				}
			}
			return true, nil
		})

	require.NoError(s.t, err, "NodeClaims for NodePool %s should become Ready, registered, "+
		"and match expected attributes", nodePoolName)
}

func (s *E2ETestSuite) TestPlatformConfig() {
	s.t.Run("PlatformConfig", func(t *testing.T) {
		t.Log("Start PlatformConfig testing")
		config := s.testConfig.PlatformConfigTest
		nodeClass, err := s.GetOciNodeClass(s.testConfig.OCINodeClass.Name)
		require.NoError(t, err)
		nodePool := &karpenterv1.NodePool{}
		poolKey := client.ObjectKey{Name: s.testConfig.NodePool.Name}
		require.NoError(t, s.ctrlClient.Get(s.ctx, poolKey, nodePool))
		deployment := &appsv1.Deployment{}
		require.NoError(t, s.ctrlClient.Get(s.ctx, client.ObjectKey{
			Name: s.testConfig.TestDeployment.Name, Namespace: s.testConfig.Namespace,
		}, deployment))
		originalClass, originalPool := nodeClass.DeepCopy(), nodePool.DeepCopy()
		originalReplicas := lo.FromPtr(deployment.Spec.Replicas)

		// Restore shared fixtures before subsequent tests, including after an assertion fails.
		t.Cleanup(func() {
			if err := s.scaleTestDeployment(0); err != nil {
				t.Errorf("Failed to scale down after PlatformConfig: %v", err)
			}
			currentClass, err := s.GetOciNodeClass(s.testConfig.OCINodeClass.Name)
			if err != nil {
				t.Errorf("Failed to get OCINodeClass during PlatformConfig cleanup: %v", err)
			} else {
				patched := currentClass.DeepCopy()
				patched.Spec.PlatformConfig = originalClass.Spec.PlatformConfig.DeepCopy()
				patched.Spec.ShapeConfigs = originalClass.DeepCopy().Spec.ShapeConfigs
				patched.Spec.KubeletConfig = originalClass.Spec.KubeletConfig.DeepCopy()
				if err := s.ctrlClient.Patch(s.ctx, patched, client.MergeFrom(currentClass)); err != nil {
					t.Errorf("Failed to restore OCINodeClass after PlatformConfig: %v", err)
				}
			}
			currentPool := &karpenterv1.NodePool{}
			if err := s.ctrlClient.Get(s.ctx, poolKey, currentPool); err != nil {
				t.Errorf("Failed to get NodePool during PlatformConfig cleanup: %v", err)
			} else {
				patched := currentPool.DeepCopy()
				patched.Spec.Template.Spec.Requirements = originalPool.DeepCopy().Spec.Template.Spec.Requirements
				patched.Spec.Disruption = originalPool.DeepCopy().Spec.Disruption
				if err := s.ctrlClient.Patch(s.ctx, patched, client.MergeFrom(currentPool)); err != nil {
					t.Errorf("Failed to restore NodePool after PlatformConfig: %v", err)
				}
			}
			// Restore consolidation before waiting for empty nodes to be removed.
			if err := s.waitForNoTestNodeClaims(); err != nil {
				t.Errorf("NodeClaims remained after PlatformConfig cleanup: %v", err)
			}
			if err := s.scaleTestDeployment(originalReplicas); err != nil {
				t.Errorf("Failed to restore deployment replicas after PlatformConfig: %v", err)
			}
		})

		require.NoError(t, s.scaleTestDeployment(0))
		require.NoError(t, s.waitForNoTestNodeClaims())
		require.NoError(t, s.ctrlClient.Get(s.ctx, poolKey, nodePool))
		require.NoError(t, s.PatchNodePoolRequirements(nodePool, []string{
			corev1.LabelInstanceTypeStable, corev1.LabelArchStable, corev1.LabelOSStable,
			ociv1beta1.OciInstanceShape, karpenterv1.CapacityTypeLabelKey,
		}, map[string][]string{
			corev1.LabelArchStable:      {"amd64"},
			corev1.LabelOSStable:        {"linux"},
			ociv1beta1.OciInstanceShape: {config.Shape},
			karpenterv1.CapacityTypeLabelKey: {
				karpenterv1.CapacityTypeSpot, karpenterv1.CapacityTypeReserved, karpenterv1.CapacityTypeOnDemand,
			},
		}))
		require.NoError(t, s.ctrlClient.Get(s.ctx, poolKey, nodePool))
		patchedPool := nodePool.DeepCopy()
		// Keep initial launch assertions stable while allowing drift replacement.
		patchedPool.Spec.Disruption.ConsolidateAfter = karpenterv1.NillableDuration{}
		require.NoError(t, s.ctrlClient.Patch(s.ctx, patchedPool, client.MergeFrom(nodePool)))
		require.NoError(t, s.patchOCINodeClass(func(p *ociv1beta1.OCINodeClass) {
			p.Spec.ShapeConfigs = createShapeConfig([]ociv1beta1.ShapeConfig{config.ShapeConfig})
			p.Spec.KubeletConfig = config.KubeletConfig.DeepCopy()
		}))

		cases := []struct {
			name     string
			expected PlatformConfigTestCase
		}{
			{"PlatformConfigAdd", config.Initial},
			{"PlatformConfigDrift", config.Drift},
		}
		for _, tc := range cases {
			// Drift verification requires a successful initial launch.
			if !t.Run(tc.name, func(t *testing.T) {
				if !lo.FromPtr(tc.expected.PlatformConfig.MemoryEncryptionEnabled) {
					// Keep the Shielded replacement on-demand after removing the encryption restriction.
					require.NoError(t, s.ctrlClient.Get(s.ctx, poolKey, nodePool))
					require.NoError(t, s.PatchNodePoolRequirements(nodePool,
						[]string{karpenterv1.CapacityTypeLabelKey}, map[string][]string{
							karpenterv1.CapacityTypeLabelKey: {karpenterv1.CapacityTypeOnDemand},
						}))
				}
				require.NoError(t, s.patchOCINodeClass(func(p *ociv1beta1.OCINodeClass) {
					p.Spec.PlatformConfig = tc.expected.PlatformConfig.DeepCopy()
				}), "Failed to patch OCINodeClass for %s", tc.name)
				s.ensureDeploymentReplicas(s.testConfig.TestDeployment.Name, s.testConfig.Namespace,
					s.testConfig.TestDeployment.Replicas)
				require.NoError(t, s.waitAndVerifyNodes(s.verifyPlatformConfig, tc.expected),
					"Nodes should reflect the platform config change for %s", tc.name)
				s.verifyNodeClaim(s.testConfig.NodePool.Name, karpenterv1.CapacityTypeOnDemand,
					s.testConfig.OCINodeClass.ImageId)
				require.NoError(t, s.checkPodsReady(s.testConfig.TestDeployment.Name,
					int(s.testConfig.TestDeployment.Replicas)), "All pods should be running after %s", tc.name)
			}) {
				return
			}
		}
	})
}

func (s *E2ETestSuite) verifyPlatformConfig(node *corev1.Node, expected any) bool {
	want := expected.(PlatformConfigTestCase)
	config := s.testConfig.PlatformConfigTest
	if !node.DeletionTimestamp.IsZero() {
		return false
	}
	instance, err := s.getInstance(node)
	require.NoError(s.t, err, "Should be able to get instance details")
	if lo.FromPtr(instance.Shape) != config.Shape ||
		instance.LifecycleState != ocicore.InstanceLifecycleStateRunning || instance.ShapeConfig == nil {
		return false
	}
	if lo.FromPtr(instance.ShapeConfig.Ocpus) != *config.ShapeConfig.Ocpus ||
		lo.FromPtr(instance.ShapeConfig.MemoryInGBs) != *config.ShapeConfig.MemoryInGbs ||
		instance.ShapeConfig.BaselineOcpuUtilization !=
			ocicore.InstanceShapeConfigBaselineOcpuUtilizationEnum(lo.FromPtr(config.ShapeConfig.BaselineOcpuUtilization)) {
		return false
	}
	platform, ok := instance.PlatformConfig.(ocicore.AmdVmPlatformConfig)
	if !ok {
		s.t.Logf("Node %s has platform config %T; expected AMD VM", node.Name, instance.PlatformConfig)
		return false
	}
	for _, setting := range []struct {
		name     string
		actual   *bool
		expected *bool
	}{
		{"memory encryption", platform.IsMemoryEncryptionEnabled, want.PlatformConfig.MemoryEncryptionEnabled},
		{"Secure Boot", platform.IsSecureBootEnabled, want.PlatformConfig.SecureBootEnabled},
		{"TPM", platform.IsTrustedPlatformModuleEnabled, want.PlatformConfig.TrustedPlatformModuleEnabled},
		{"Measured Boot", platform.IsMeasuredBootEnabled, want.PlatformConfig.MeasuredBootEnabled},
		{"SMT", platform.IsSymmetricMultiThreadingEnabled, want.PlatformConfig.SymmetricMultiThreadingEnabled},
	} {
		if setting.expected != nil && (setting.actual == nil || *setting.actual != *setting.expected) {
			s.t.Logf("Node %s does not yet have %s=%t", node.Name, setting.name, *setting.expected)
			return false
		}
	}
	if instance.PreemptibleInstanceConfig != nil ||
		(lo.FromPtr(want.PlatformConfig.MemoryEncryptionEnabled) && lo.FromPtr(instance.CapacityReservationId) != "") {
		s.t.Logf("Node %s has unexpected preemptible or confidential reservation settings", node.Name)
		return false
	}

	claims := &karpenterv1.NodeClaimList{}
	require.NoError(s.t, s.ctrlClient.List(s.ctx, claims,
		client.MatchingLabels{NodePoolLabel: s.testConfig.NodePool.Name}))
	claim, found := lo.Find(claims.Items, func(c karpenterv1.NodeClaim) bool {
		return c.Status.NodeName == node.Name && c.Status.ProviderID == node.Spec.ProviderID &&
			c.DeletionTimestamp.IsZero()
	})
	if !found {
		return false
	}
	for name, resources := range map[string]corev1.ResourceList{
		"Node capacity": node.Status.Capacity, "NodeClaim capacity": claim.Status.Capacity,
	} {
		if !resources.Cpu().Equal(resource.MustParse(want.CPU)) || !resources.Pods().Equal(resource.MustParse(want.Pods)) {
			s.t.Logf("%s CPU=%s pods=%s; expected CPU=%s pods=%s", name,
				resources.Cpu(), resources.Pods(), want.CPU, want.Pods)
			return false
		}
	}
	for name, resources := range map[string]corev1.ResourceList{
		"Node allocatable": node.Status.Allocatable, "NodeClaim allocatable": claim.Status.Allocatable,
	} {
		if !resources.Cpu().Equal(resource.MustParse(want.AllocatableCPU)) ||
			!resources.Pods().Equal(resource.MustParse(want.Pods)) {
			s.t.Logf("%s CPU=%s pods=%s; expected CPU=%s pods=%s", name,
				resources.Cpu(), resources.Pods(), want.AllocatableCPU, want.Pods)
			return false
		}
	}
	kubelet, err := s.getKubeletConfig(node.Name)
	require.NoError(s.t, err)
	return kubelet.KubeletConfig.PodsPerCore == lo.FromPtr(config.KubeletConfig.PodsPerCore) &&
		kubelet.KubeletConfig.MaxPods == lo.FromPtr(config.KubeletConfig.MaxPods)
}
