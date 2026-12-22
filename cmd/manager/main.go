/*
Copyright 2023.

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

package main

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"net/http"
	_ "net/http/pprof" //nolint:gosec // G108: pprof only enabled via --start-pprof and bound to localhost:6060
	"net/url"
	"os"
	"time"

	crtls "github.com/openshift/controller-runtime-common/pkg/tls"
	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	configv1 "github.com/openshift/api/config/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	"github.com/kelseyhightower/envconfig"
	bmh_v1alpha1 "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	hivev1 "github.com/openshift/hive/apis/hive/v1"
	"github.com/sirupsen/logrus"

	"github.com/openshift/image-based-install-operator/api/v1alpha1"
	"github.com/openshift/image-based-install-operator/controllers"
	"github.com/openshift/image-based-install-operator/internal/credentials"
	"github.com/openshift/image-based-install-operator/internal/installer"
	"github.com/openshift/image-based-install-operator/internal/monitor"
	"github.com/openshift/image-based-install-operator/internal/tlsconfig"
	webhookv1alpha1 "github.com/openshift/image-based-install-operator/internal/webhook/v1alpha1"
	//+kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(v1alpha1.AddToScheme(scheme))
	utilruntime.Must(bmh_v1alpha1.AddToScheme(scheme))
	utilruntime.Must(hivev1.AddToScheme(scheme))
	utilruntime.Must(configv1.AddToScheme(scheme))
	//+kubebuilder:scaffold:scheme
}

func main() {
	var enableLeaderElection bool
	var runWithPPROF bool
	var probeAddr string
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.BoolVar(&runWithPPROF, "start-pprof", false,
		"Enable pprof for debugging.")
	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	logger := logrus.New()
	logger.SetReportCaller(true)

	if runWithPPROF {
		go startPPROF(logger)
	}

	ctx, cancel := context.WithCancel(ctrl.SetupSignalHandler())
	defer cancel()

	restCfg := ctrl.GetConfigOrDie()
	tlsResult, err := tlsconfig.ResolveTLSConfig(context.Background(), restCfg)
	if err != nil {
		setupLog.Error(err, "unable to resolve TLS config")
		os.Exit(1)
	}
	logger.Infof("TLS adherence: %v, TLS profile: %v", tlsResult.TLSAdherencePolicy, tlsResult.TLSProfileSpec)

	mgr, err := ctrl.NewManager(restCfg, ctrl.Options{
		Scheme: scheme,
		Metrics: metricsserver.Options{
			BindAddress: "0",
		},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "e21b2704.openshift.io",
		WebhookServer: webhook.NewServer(webhook.Options{
			Port:    9443,
			CertDir: "/webhook-certs",
			TLSOpts: []func(*tls.Config){tlsResult.TLSConfig, crtls.SetNextProtos(crtls.HTTP1NextProtos...)},
		}),
		Cache: cache.Options{
			ByObject: map[client.Object]cache.ByObject{
				&corev1.Secret{}: {
					Label: labels.SelectorFromSet(
						labels.Set{
							credentials.SecretResourceLabel: credentials.SecretResourceValue,
						},
					),
				},
			},
		},
		// LeaderElectionReleaseOnCancel defines if the leader should step down voluntarily
		// when the Manager ends. This requires the binary to immediately end when the
		// Manager is stopped, otherwise, this setting is unsafe. Setting this significantly
		// speeds up voluntary leader transitions as the new leader don't have to wait
		// LeaseDuration time first.
		//
		// In the default scaffold provided, the program ends immediately after
		// the manager stops, so would be fine to enable this option. However,
		// if you are doing or is intended to do any operation such as perform cleanups
		// after the manager stops then its usage might be unsafe.
		// LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	controllerOptions := &controllers.ImageClusterInstallReconcilerOptions{}
	if err := envconfig.Process("image-based-install-operator", controllerOptions); err != nil { //nolint:govet // shadow: err in if scope
		setupLog.Error(err, "unable to process envconfig")
		os.Exit(1)
	}
	credentialsManager := credentials.Credentials{
		Client: mgr.GetClient(),
		Log:    logger,
		Scheme: mgr.GetScheme(),
	}

	baseURL, err := serviceURL(controllerOptions)
	if err != nil {
		setupLog.Error(err, "failed to determine route base URL")
		os.Exit(1)
	}

	if err = (&controllers.ImageClusterInstallReconciler{
		Client:          mgr.GetClient(),
		Credentials:     credentialsManager,
		Log:             logger,
		Scheme:          mgr.GetScheme(),
		Options:         controllerOptions,
		BaseURL:         baseURL,
		NoncachedClient: mgr.GetAPIReader(),
		Installer:       installer.NewInstaller(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ImageClusterInstall")
		os.Exit(1)
	}

	if err = (&controllers.ImageClusterInstallMonitor{
		Client:                       mgr.GetClient(),
		Log:                          logger,
		Scheme:                       mgr.GetScheme(),
		DefaultInstallTimeout:        time.Hour,
		GetSpokeClusterInstallStatus: monitor.GetClusterInstallStatus,
		Options:                      controllerOptions,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create monitor", "controller", "ImageClusterInstallMonitor")
		os.Exit(1)
	}

	if err := (&crtls.SecurityProfileWatcher{
		Client:                    mgr.GetClient(),
		InitialTLSAdherencePolicy: tlsResult.TLSAdherencePolicy,
		InitialTLSProfileSpec:     tlsResult.TLSProfileSpec,
		OnAdherencePolicyChange: func(_ context.Context, oldPolicy, newPolicy configv1.TLSAdherencePolicy) {
			logger.Infof("TLS adherence policy has changed, shutting down to reload, oldPolicy: %v, newPolicy: %v",
				oldPolicy, newPolicy)
			cancel()
		},
		OnProfileChange: func(_ context.Context, oldProfile, newProfile configv1.TLSProfileSpec) {
			logger.Infof("TLS profile has changed, shutting down to reload, oldProfile: %v, newProfile: %v",
				oldProfile, newProfile)
			cancel()
		},
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create TLS security profile watcher")
		os.Exit(1)
	}

	if err = webhookv1alpha1.SetupImageClusterInstallWebhookWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create webhook", "webhook", "ImageClusterInstall")
		os.Exit(1)
	}
	//+kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	go EnqueueExistingImageClusterInstall(mgr)

	setupLog.Info("starting manager")
	if err := mgr.Start(ctx); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

func EnqueueExistingImageClusterInstall(mgr manager.Manager) {
	ctx := context.Background()

	// Wait for cache to sync
	setupLog.Info("Waiting for cache to sync...")
	if synced := mgr.GetCache().WaitForCacheSync(ctx); !synced {
		setupLog.Error(fmt.Errorf("Failed to wait for cache to sync"), "failed to wait for cache to sync while enqueuing existing ImageClusterInstall")
		os.Exit(1)
	}
	setupLog.Info("Cache successfully started and synced")

	// List existing resources and enqueue those with ClusterInstallCompleted condition false
	var icilList v1alpha1.ImageClusterInstallList
	if err := mgr.GetClient().List(ctx, &icilList); err != nil {
		setupLog.Error(err, "Failed to list ImageClusterInstall")
		os.Exit(1)
	}

	for _, ici := range icilList.Items {
		if !controllers.InstallationCompleted(&ici) {
			setupLog.Info("Enqueuing existing ImageClusterInstall:", "namespace", ici.Namespace, "name", ici.Name)
			// Triggers reconciliation
			if err := mgr.GetClient().Status().Update(ctx, &ici); err != nil {
				setupLog.Info("Failed to requeue ImageClusterInstall", "namespace", ici.Namespace, "name", ici.Name)
			}
		}
	}
}

func serviceURL(opts *controllers.ImageClusterInstallReconcilerOptions) (string, error) {
	if opts.ServiceName == "" || opts.ServiceNamespace == "" || opts.ServiceScheme == "" {
		return "", fmt.Errorf("SERVICE_NAME, SERVICE_NAMESPACE, and SERVICE_SCHEME must be set")
	}

	host := fmt.Sprintf("%s.%s.svc", opts.ServiceName, opts.ServiceNamespace)
	if opts.ServicePort != "" {
		host = fmt.Sprintf("%s:%s", host, opts.ServicePort)
	}

	return (&url.URL{Scheme: opts.ServiceScheme, Host: host}).String(), nil
}

func startPPROF(log *logrus.Logger) {
	log.Printf("Starting pprof... log level: %s\n", log.Level)
	srv := http.Server{
		Addr:         "localhost:6060",
		WriteTimeout: 600 * time.Second,
		ReadTimeout:  5 * time.Second,
	}
	err := srv.ListenAndServe()
	if err != nil {
		log.Errorf("Failed to start pprof: %s", err)
	}
}
