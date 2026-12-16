package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/kelseyhightower/envconfig"
	assistedinstallercontroller "github.com/openshift/assisted-installer/src/assisted_installer_controller"
	"github.com/openshift/assisted-installer/src/common"
	"github.com/openshift/assisted-installer/src/config"
	"github.com/openshift/assisted-installer/src/inventory_client"
	"github.com/openshift/assisted-installer/src/k8s_client"
	"github.com/openshift/assisted-installer/src/main/drymock"
	"github.com/openshift/assisted-installer/src/ops"
	"github.com/openshift/assisted-installer/src/ops/execute"
	"github.com/openshift/assisted-installer/src/utils"
	"github.com/openshift/assisted-service/client/installer"
	"github.com/openshift/assisted-service/models"
	"github.com/openshift/assisted-service/pkg/secretdump"
	"github.com/sirupsen/logrus"
	gomock "go.uber.org/mock/gomock"
	certificatesv1 "k8s.io/api/certificates/v1"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// Added this way to be able to test it
var (
	exit                        = os.Exit
	waitForInstallationInterval = 1 * time.Minute
	// How long the agent-based controller keeps running after the cluster is
	// installed, to finish applying the Day-1 operator CRs.
	waitForOperatorManifestsTimeout = 20 * time.Minute
	// How long the agent-based controller keeps approving CSRs after all expected
	// control-plane nodes have joined, waiting for their kubelet serving CSRs.
	waitForServingCSRsTimeout = 10 * time.Minute
)

// kube-controller-manager deletes approved CSRs after an hour, so a node that joined
// longer ago than this may no longer have an approved kubelet serving CSR to find.
const approvedCSRRetention = 1 * time.Hour

var Options struct {
	ControllerConfig assistedinstallercontroller.ControllerConfig
}

const (
	maximumInventoryClientRetries = 15
	maximumErrorsBeforeExit       = 3
	bootstrapKubeconfigForSNO     = "/tmp/bootstrap-secrets/kubeconfig"
	pullSecretPath                = "/etc/assisted-installer-controller/token"
	olmOperatorManifestsConfigMap = "olm-operator-manifests"
)

func DryRebootComplete() bool {
	if _, err := os.Stat(Options.ControllerConfig.DryFakeRebootMarkerPath); err == nil {
		return true
	}

	return false
}

func main() {
	logger := logrus.New()
	logger.SetReportCaller(true)
	err := envconfig.Process("myapp", &Options)
	if err != nil {
		log.Fatal(err.Error())
	}

	token, err := parsePullSecretToken(logger, pullSecretPath)
	if err != nil {
		log.Fatalf("Failed to parse pull secret token: %v", err)
	}

	Options.ControllerConfig.PullSecretToken = token

	if Options.ControllerConfig.DryRunEnabled {
		if err = config.DryParseClusterHosts(Options.ControllerConfig.DryRunClusterHostsPath, &Options.ControllerConfig.ParsedClusterHosts); err != nil {
			log.Fatalf("Failed to parse dry cluster hosts: %v", err)
		}

		// In dry run mode, we need to wait for the reboot to complete before starting the controller
		for !DryRebootComplete() {
			time.Sleep(time.Second * 1)
		}
	}

	logFile, err := os.OpenFile(common.ControllerLogFile, os.O_CREATE|os.O_APPEND|os.O_RDWR, 0666)
	if err != nil {
		log.Fatal(err.Error())
	}
	mw := io.MultiWriter(os.Stdout, logFile)
	logger.SetOutput(mw)

	logger.Infof("Start running Assisted-controller. Configuration is:\n %s", secretdump.DumpSecretStruct(Options.ControllerConfig))

	executor := execute.NewExecutor(&config.Config{}, logger, false)
	o := ops.NewOps(logger, executor)

	var kc k8s_client.K8SClient
	if !Options.ControllerConfig.DryRunEnabled {
		// in case of sno we want controller to start as fast as possible,
		//in that case we want to use kubeconfig from filesystem and not pulling it from api
		k8sConfigPath := ""
		if _, errB := os.Stat(bootstrapKubeconfigForSNO); errB == nil {
			k8sConfigPath = bootstrapKubeconfigForSNO
		}
		kc, err = k8s_client.NewK8SClient(k8sConfigPath, logger)
		if err != nil {
			log.Fatalf("Failed to create k8 client %v", err)
		}
	} else {
		mockController := gomock.NewController(logger)
		kc = k8s_client.NewMockK8SClient(mockController)
		mock, _ := kc.(*k8s_client.MockK8SClient)
		drymock.PrepareControllerDryMock(mock, logger, o, Options.ControllerConfig.ParsedClusterHosts)
	}

	err = kc.SetProxyEnvVars()
	if err != nil {
		log.Fatalf("Failed to set env vars for installer-controller pod %v", err)
	}

	// everything in assisted-controller runs in loops, we prefer to fail early on error and to retry on the next loop
	// this will allow us to show service error more quickly
	// Currently we will retry maximum for 10 times per call
	client, err := inventory_client.CreateInventoryClientWithDelay(Options.ControllerConfig.ClusterID,
		Options.ControllerConfig.URL, Options.ControllerConfig.PullSecretToken, Options.ControllerConfig.SkipCertVerification,
		Options.ControllerConfig.CACertPath, logger, utils.ProxyFromEnvVars, inventory_client.DefaultRetryMinDelay,
		inventory_client.DefaultRetryMaxDelay, maximumInventoryClientRetries, inventory_client.DefaultMinRetries)
	if err != nil {
		log.Fatalf("Failed to create inventory client %v", err)
	}

	rn := assistedinstallercontroller.NewRebootsNotifier(o, client, Options.ControllerConfig.NotifyNumReboots, logger)
	defer rn.Finalize()
	assistedController := assistedinstallercontroller.NewController(logger,
		Options.ControllerConfig,
		o,
		client,
		kc,
		rn,
	)

	var wg sync.WaitGroup
	mainContext, mainContextCancel := context.WithCancel(context.Background())

	// No need to cancel with context, will finish quickly
	// we should fix try to fix dns service issue as soon as possible
	if !Options.ControllerConfig.DryRunEnabled {
		// This check is unnecessary in dry run mode, and mocking for it is complicated
		go assistedController.HackDNSAddressConflict(&wg)
		wg.Add(1)
	}

	ephemeralService := common.EphemeralAssistedService(kc, logger)
	var cluster *models.Cluster
	var platformType models.PlatformType
	removeUninitializedTaint := false
	if ephemeralService {
		if Options.ControllerConfig.ControlPlaneCount == 1 {
			// When the agent-based installer installs a SNO cluster, assisted-service
			// will never be reachable because it will not be running after the boostrap
			// node reboots to become the SNO cluster. SetReadyState will never be
			// able to get a connection to assisted-service in this circumstance.
			//
			// Using the k8s client to access the cluster can be done once the cluster is
			// available.
			logger.Warnf("cluster is SNO and assisted-service ephemeral, skipping access to assisted-service API")

			wg.Add(1)
			operatorManifestsApplied := make(chan bool, 1)
			go func() {
				operatorManifestsApplied <- assistedController.PostInstallConfigsK8sClient(mainContext, &wg, bootstrapKubeconfigForSNO)
			}()

			waitForInstallationAgentBasedInstaller(mainContext, kc, logger, false, 0)
			if err := waitForOperatorManifests(kc, Options.ControllerConfig.Namespace, operatorManifestsApplied, waitForOperatorManifestsTimeout, logger); err != nil {
				logger.WithError(err).Warn("Some operator CRs may be missing")
			}
			return
		}
		// With the agent-based installer, assisted-service runs on the bootstrap node.
		// We do not need to wait for an extended amount of time to reach assisted-service
		// because it should be running on the local network.
		cluster = assistedController.SetReadyState(5 * time.Minute)
		if cluster == nil {
			// assisted-service may no longer be available after bootstrap node reboots
			// and assisted-installer-controller is restarted. In this case, we try
			// to determine the platform type by looking at the install-config stored
			// in the cluster-config-v1 ConfigMap.
			logger.Warnf("SetReadyState timed out fetching cluster from ephemeral assisted-service")
			pt, err := common.GetPlatformTypeFromInstallConfig(kc, logger)
			if err != nil {
				logger.Warnf("error determining platform type from install-config: %v", err)
			} else {
				platformType = pt
				logger.Infof("platform type from install-config: %v", platformType)
			}
		}
	} else {
		cluster = assistedController.SetReadyState(assistedinstallercontroller.WaitTimeout)
		if cluster == nil {
			logger.Fatal("Failed to retrieve cluster from assisted service")
		}
	}
	if cluster != nil {
		platformType = *cluster.Platform.Type
	}
	removeUninitializedTaint = common.RemoveUninitializedTaint(mainContext, client, kc, logger, platformType, Options.ControllerConfig.OpenshiftVersion, ephemeralService)
	logger.Infof("Remove uninitialized taint: %v", removeUninitializedTaint)

	// While adding new routine don't miss to add wg.add(1)
	// without adding it will panic

	defer func() {
		// stop all go routines
		mainContextCancel()
		logger.Infof("Waiting for all go routines to finish")
		wg.Wait()
		logger.Infof("Finished all")
	}()

	go assistedController.WaitAndUpdateNodesStatus(mainContext, &wg, removeUninitializedTaint)
	wg.Add(1)
	// Receives the result of PostInstallConfigsK8sClient, i.e. whether it applied
	// the operator CRs. Only used by the agent-based installer.
	operatorManifestsApplied := make(chan bool, 1)
	if ephemeralService {
		go func() {
			operatorManifestsApplied <- assistedController.PostInstallConfigsK8sClient(mainContext, &wg, "")
		}()
	} else {
		go assistedController.PostInstallConfigs(mainContext, &wg)
	}
	wg.Add(1)

	if cluster != nil && *cluster.Platform.Type == models.PlatformTypeBaremetal {
		go assistedController.UpdateBMHs(mainContext, &wg)
		wg.Add(1)
	} else {
		logger.Infof("Cluster platform is not %s, skipping BMH", models.PlatformTypeBaremetal)
	}

	go assistedController.UploadLogs(mainContext, &wg, ephemeralService)
	wg.Add(1)

	go assistedController.UpdateNodeLabels(mainContext, &wg)
	wg.Add(1)

	// monitoring installation by cluster status
	if ephemeralService {
		waitForInstallationAgentBasedInstaller(mainContext, kc, logger, removeUninitializedTaint, Options.ControllerConfig.ControlPlaneCount)
		// Returning runs the deferred mainContextCancel(), which would stop the
		// goroutine applying the operator CRs, so wait for it first.
		if err := waitForOperatorManifests(kc, Options.ControllerConfig.Namespace, operatorManifestsApplied, waitForOperatorManifestsTimeout, logger); err != nil {
			logger.WithError(err).Warn("Some operator CRs may be missing")
		}
	} else {
		waitForInstallation(client, logger, assistedController)
	}
}

// waitForInstallation monitor cluster status and is blocking main from cancelling all go routine s
// if cluster status is (cancelled,installed) there is no need to continue and we will exit.
// if cluster is in error, in addition to stop waiting we need to set error status to tell upload logs to send must-gather.
// if we have maximumErrorsBeforeExit GetClusterNotFound/GetClusterUnauthorized errors in a row we force exiting controller
func waitForInstallation(client inventory_client.InventoryClient, log logrus.FieldLogger, controller assistedinstallercontroller.Controller) {
	log.Infof("monitor cluster installation status")
	reqCtx := utils.GenerateRequestContext()
	errCounter := 0

	for {
		time.Sleep(waitForInstallationInterval)
		cluster, err := client.GetCluster(reqCtx, false)
		if err != nil {
			// In case cluster was deleted or controller is not authorised
			// we should exit controller after maximumErrorsBeforeExit errors
			// in case cluster was deleted we should exit immediately
			switch err.(type) {
			case *installer.V2GetClusterNotFound:
				errCounter = errCounter + maximumErrorsBeforeExit
				log.WithError(err).Errorf("Cluster was not found in inventory or user is not authorized")
			case *installer.V2GetClusterUnauthorized:
				errCounter++
				log.WithError(err).Errorf("User is not authenticated to perform the operation")
			}

			// if we get maximumErrorsBeforeExit errors in a row
			// there is no point to try to reach assisted service
			// we should exit with 0 cause in case of another exit status
			// job will restart assisted-controller.
			if errCounter >= maximumErrorsBeforeExit {
				log.Infof("Got more than %d errors from assisted service in a row, exiting", maximumErrorsBeforeExit)
				exit(0)
			}
			continue
		}
		// reset error counter in case no error occurred
		errCounter = 0
		finished := didInstallationFinish(*cluster.Status, log, controller.GetStatus())
		if finished {
			return
		}
	}
}

// The agent-based installer version of waitForInstallation only uses the kubernetes
// client to determine if the cluster installation has finished. It does not use
// the inventory client because assisted-service is deployed on the bootstrap node
// and when the bootstrap node reboots to join the cluster, assisted-service becomes
// unavailable.
//
// When expectedNodes > 0, the function waits not only for ClusterVersion Available=True
// but also for all expected nodes to join the cluster, and then for their kubelet
// serving CSRs to be approved. This prevents the controller from exiting before the
// rendezvous (bootstrap) node has rebooted and joined, which is necessary because
// returning cancels the controller's ApproveCsrs goroutine, and nothing else approves
// the rendezvous node's kubelet CSRs. The node creates its serving CSR a few seconds
// after its Node object, so waiting only for the Node is not enough. Without an
// approved serving CSR the kubelet has no serving certificate, and logs, exec and
// port-forward to the node fail. The wait for serving CSRs is bounded by
// waitForServingCSRsTimeout.
func waitForInstallationAgentBasedInstaller(ctx context.Context, kubeClient k8s_client.K8SClient, log logrus.FieldLogger, removeUninitializedTaint bool, expectedNodes int) {
	clusterVersionAvailable := false
	var allNodesJoinedAt time.Time
	ticker := time.NewTicker(waitForInstallationInterval)
	defer ticker.Stop()
	for {
		if removeUninitializedTaint {
			// After the boostrap node has rebooted, assisted-service becomes unavailable
			// and nodes can no longer be untainted through
			// assistedController.WaitAndUpdateNodesStatus(mainContext, &wg, removeUninitializedTaint).
			// because the call to retrieve hosts (c.ic.GetHosts(ctxReq, log, ignoreStatuses))
			// will fail immediately.
			// Here we have an alternative mechanism to untaint nodes when
			// assisted-service is no longer available.
			nodes, err := kubeClient.ListNodes()
			if err != nil {
				log.WithError(err).Error("Failed to get list of nodes from k8s client")
			}
			for _, node := range nodes.Items {
				if err := kubeClient.UntaintNode(node.Name); err != nil {
					log.WithError(err).Errorf("Failed to remove uninitialized taint from node %s", node.Name)
					continue
				}
			}
		}
		if !clusterVersionAvailable {
			clusterVersion, err := kubeClient.GetClusterVersion()
			if err != nil {
				log.WithError(err).Error("Failed to get cluster version from k8s client")
			} else {
				for _, condition := range clusterVersion.Status.Conditions {
					if condition.Type == "Available" && condition.Status == "True" {
						clusterVersionAvailable = true
						log.Info("ClusterVersion Available=True")
						break
					}
				}
			}
		}
		if clusterVersionAvailable {
			if expectedNodes <= 0 {
				return
			}
			nodes, err := kubeClient.ListNodesByRole("master")
			if err != nil {
				log.WithError(err).Errorf("Failed to list control-plane nodes while waiting for all nodes to join")
			} else if len(nodes.Items) >= expectedNodes {
				if allNodesJoinedAt.IsZero() {
					log.Infof("All expected control-plane nodes have joined the cluster (%d/%d)", len(nodes.Items), expectedNodes)
					allNodesJoinedAt = time.Now()
				}
				missing, err := nodesWithoutApprovedServingCSR(kubeClient, nodes, time.Now())
				if err != nil {
					log.WithError(err).Error("Failed to list CSRs while waiting for kubelet serving CSRs")
				} else if len(missing) == 0 {
					log.Info("All control-plane nodes have an approved kubelet serving CSR")
					return
				}
				if time.Since(allNodesJoinedAt) >= waitForServingCSRsTimeout {
					log.Warnf("Timed out after %s waiting for kubelet serving CSRs to be approved for nodes %v", waitForServingCSRsTimeout, missing)
					return
				}
				if err == nil {
					log.Infof("Waiting for kubelet serving CSRs to be approved for nodes %v", missing)
				}
			} else {
				log.Infof("Waiting for all control-plane nodes to join the cluster (%d/%d)", len(nodes.Items), expectedNodes)
			}
		}
		if !clusterVersionAvailable {
			log.Infof("ClusterVersion Available!=True, sleeping %s", waitForInstallationInterval)
		}
		select {
		case <-ctx.Done():
			log.Info("Context cancelled, exiting waitForInstallationAgentBasedInstaller")
			return
		case <-ticker.C:
		}
	}
}

// nodesWithoutApprovedServingCSR returns the names of the given nodes that don't have
// an approved kubelet serving CSR. Nodes created more than approvedCSRRetention before
// now are skipped, since their approved CSRs may already have been deleted. CSRs are
// only listed if there is a node to check.
func nodesWithoutApprovedServingCSR(kubeClient k8s_client.K8SClient, nodes *v1.NodeList, now time.Time) ([]string, error) {
	var recent []string
	for _, node := range nodes.Items {
		if now.Sub(node.CreationTimestamp.Time) < approvedCSRRetention {
			recent = append(recent, node.Name)
		}
	}
	if len(recent) == 0 {
		return nil, nil
	}

	csrs, err := kubeClient.ListCsrs()
	if err != nil {
		return nil, err
	}
	approved := make(map[string]bool)
	for _, csr := range csrs.Items {
		if csr.Spec.SignerName != certificatesv1.KubeletServingSignerName {
			continue
		}
		for _, condition := range csr.Status.Conditions {
			if condition.Type == certificatesv1.CertificateApproved {
				approved[strings.TrimPrefix(csr.Spec.Username, "system:node:")] = true
				break
			}
		}
	}

	var missing []string
	for _, name := range recent {
		if !approved[name] {
			missing = append(missing, name)
		}
	}
	return missing, nil
}

func didInstallationFinish(clusterStatus string, log logrus.FieldLogger, status *assistedinstallercontroller.ControllerStatus) bool {
	log.Info("Checking if the cluster installation finished...")
	switch clusterStatus {
	case models.ClusterStatusError:
		log.Infof("Cluster installation failed.")
		status.Error()
		return true
	case models.ClusterStatusCancelled:
		log.Infof("Cluster installation aborted. Signal the status")
		return true
	case models.ClusterStatusInstalled:
		log.Infof("Cluster installation successfully finished.")
		return true
	case models.ClusterStatusAddingHosts:
		log.Infof("Cluster is day2")
		return true
	}
	return false
}

func parsePullSecretToken(log logrus.FieldLogger, path string) (string, error) {
	content, err := os.ReadFile(path)
	ret := string(content)

	if err != nil {
		switch {
		case os.IsNotExist(err):
			log.Infof("Pull secret file %s does not exist, fall back to PULL_SECRET_TOKEN env variable", path)

			ret = os.Getenv("PULL_SECRET_TOKEN")
		default:
			return "", fmt.Errorf("failed to read pull secret file %s: %w", path, err)
		}
	}

	return strings.TrimSpace(ret), nil
}

// waitForOperatorManifests waits until the goroutine that applies the Day-1 operator
// CRs from the olm-operator-manifests ConfigMap has finished, or until timeout. The
// goroutine sends on applied whether it applied the CRs. It is called after the
// cluster is installed and before the controller exits. Without it, exiting cancels
// the CR goroutine and any CR not yet applied, e.g. because its operator's CSV or
// webhook isn't ready yet, is never applied. It returns an error if the CRs were not
// applied, either because the goroutine stopped without applying them or because
// the wait timed out. The controller can't do anything more about it than log it.
//
// assisted-service creates the ConfigMap only when there are operator CRs to apply,
// and it is applied with the install manifests, long before ClusterVersion is
// Available. So if it doesn't exist there is nothing to wait for. Any other lookup
// error is treated as if it exists, since the wait is bounded.
func waitForOperatorManifests(kc k8s_client.K8SClient, namespace string, applied <-chan bool, timeout time.Duration, log logrus.FieldLogger) error {
	if _, err := kc.GetConfigMap(namespace, olmOperatorManifestsConfigMap); err != nil {
		if apierrors.IsNotFound(err) {
			log.Infof("ConfigMap %s not found, no operator manifests to wait for", olmOperatorManifestsConfigMap)
			return nil
		}
		log.WithError(err).Warnf("Failed to get ConfigMap %s, waiting for operator manifests anyway", olmOperatorManifestsConfigMap)
	}

	log.Infof("Waiting up to %s for the operator manifests to be applied", timeout)
	select {
	case ok := <-applied:
		if !ok {
			return fmt.Errorf("stopped applying the operator manifests before all of them were applied")
		}
		log.Infof("Finished applying operator manifests")
		return nil
	case <-time.After(timeout):
		return fmt.Errorf("timed out after %s waiting for the operator manifests to be applied", timeout)
	}
}
