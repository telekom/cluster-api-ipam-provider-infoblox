/*
Copyright 2023 Deutsche Telekom AG.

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

// Package main is the main package of the Cluster API In-Cluster IPAM Provider.
package main

import (
	"flag"
	"io"
	"log"
	"os"

	"github.com/spf13/pflag"
	"github.com/telekom/cluster-api-ipam-provider-infoblox/api/v1alpha1"
	"github.com/telekom/cluster-api-ipam-provider-infoblox/internal/controllers"
	"github.com/telekom/cluster-api-ipam-provider-infoblox/internal/index"
	"github.com/telekom/cluster-api-ipam-provider-infoblox/internal/webhooks"
	"github.com/telekom/cluster-api-ipam-provider-infoblox/pkg/infoblox"
	"github.com/telekom/cluster-api-ipam-provider-infoblox/version"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	"k8s.io/klog/v2"
	"sigs.k8s.io/cluster-api-ipam-provider-in-cluster/pkg/ipamutil"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ipamv1 "sigs.k8s.io/cluster-api/api/ipam/v1beta2"
	"sigs.k8s.io/cluster-api/util/flags"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(ipamv1.AddToScheme(scheme))
	utilruntime.Must(clusterv1.AddToScheme(scheme))
	utilruntime.Must(v1alpha1.AddToScheme(scheme))

	//+kubebuilder:scaffold:scheme
}

func main() {
	var (
		enableLeaderElection    bool
		maxConcurrentReconciles int
		probeAddr               string
		watchNamespace          string
		watchFilter             string

		managerOptions = flags.ManagerOptions{}

		webhookOpts = webhook.Options{}
	)
	// CAPI operator assumes some flags are present so we need to comply. Without this the operator crashes
	// https://github.com/kubernetes-sigs/cluster-api-operator/pull/871
	flags.AddManagerOptions(pflag.CommandLine, &managerOptions)

	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.IntVar(&maxConcurrentReconciles, "max-concurrent-reconciles", 1,
		"Maximum number of IPAddressClaims reconciled concurrently.")
	flag.StringVar(&watchNamespace, "namespace", "",
		"Namespace that the controller watches to reconcile cluster-api objects. If unspecified, the controller watches for cluster-api objects across all namespaces.")
	flag.StringVar(&watchFilter, "watch-filter", "", "")
	flag.IntVar(&webhookOpts.Port, "webhook-port", webhook.DefaultPort,
		"Webhook Server port")
	flag.StringVar(&webhookOpts.CertDir, "webhook-cert-dir", "",
		"Webhook cert dir, only used when webhook-port is specified.")
	flag.StringVar(&webhookOpts.CertName, "webhook-cert-name", "", "Webhook cert name.")
	flag.StringVar(&webhookOpts.KeyName, "webhook-key-name", "", "Webhook key name.")

	zapOpts := zap.Options{
		Development: true,
	}
	zapOpts.BindFlags(flag.CommandLine)

	goFlagSet := flag.CommandLine
	pflag.CommandLine.AddGoFlagSet(goFlagSet)

	pflag.Parse()
	if maxConcurrentReconciles < 1 {
		setupLog.Error(os.ErrInvalid, "max-concurrent-reconciles must be greater than zero", "value", maxConcurrentReconciles)
		os.Exit(1)
	}

	tlsOpts, metricsOpts, err := flags.GetManagerOptions(managerOptions)
	if err != nil {
		setupLog.Error(err, "unable to get manager options")
		os.Exit(1)
	}
	webhookOpts.TLSOpts = tlsOpts

	// suppress logs from Infoblox client library
	log.SetOutput(io.Discard)

	// klog.Background will automatically use the right logger.
	ctrl.SetLogger(klog.Background())

	ctx := ctrl.SetupSignalHandler()

	opts := ctrl.Options{
		Scheme:                 scheme,
		Metrics:                *metricsOpts,
		WebhookServer:          webhook.NewServer(webhookOpts),
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "7bb7acb4.ipam.cluster.x-k8s.io",
	}

	if watchNamespace != "" {
		opts.Cache = cache.Options{
			DefaultNamespaces: map[string]cache.Config{
				watchNamespace: {},
			},
		}
	}

	restConfig := ctrl.GetConfigOrDie()
	restConfig.UserAgent = version.OperatorName
	mgr, err := ctrl.NewManager(restConfig, opts)
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	if err = index.SetupIndexes(ctx, mgr.GetFieldIndexer()); err != nil {
		setupLog.Error(err, "failed to setup indexes")
		os.Exit(1)
	}

	podNamespace := os.Getenv("NAMESPACE")
	infobloxClientCache := infoblox.NewClientCache(infoblox.NewClient)

	if err = (&ipamutil.ClaimReconciler{
		Client:           mgr.GetClient(),
		Scheme:           mgr.GetScheme(),
		WatchFilterValue: watchFilter,
		Adapter: &controllers.InfobloxProviderAdapter{
			K8sClient:                        mgr.GetClient(),
			K8sReader:                        mgr.GetAPIReader(),
			OperatorNamespace:                podNamespace,
			MaxConcurrentReconciles:          maxConcurrentReconciles,
			GetInfobloxClientFunc:            infobloxClientCache.Get,
			GetInfobloxClientForInstanceFunc: controllers.GetInfobloxClientForInstance,
			NewHostnameResolverFunc:          controllers.NewHostnameResolver,
		},
	}).SetupWithManager(ctx, mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "IPAddressClaim")
		os.Exit(1)
	}

	if err = (&controllers.InfobloxInstanceReconciler{
		Client:                   mgr.GetClient(),
		Scheme:                   mgr.GetScheme(),
		GetInfobloxClientFunc:    infobloxClientCache.Get,
		DeleteInfobloxClientFunc: infobloxClientCache.Delete,
		OperatorNamespace:        podNamespace,
	}).SetupWithManager(ctx, mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "InfobloxInstance")
		os.Exit(1)
	}
	if err = (&controllers.InfobloxIPPoolReconciler{
		Client:                mgr.GetClient(),
		APIReader:             mgr.GetAPIReader(),
		Scheme:                mgr.GetScheme(),
		GetInfobloxClientFunc: infobloxClientCache.Get,
		OperatorNamespace:     podNamespace,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "InfobloxIPPool")
		os.Exit(1)
	}

	if err := (&webhooks.InfobloxIPPool{Client: mgr.GetClient()}).SetupWebhookWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create webhook", "webhook", "InfobloxIPPool")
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

	setupLog.Info("starting manager", "version", version.Get().String())
	if err := mgr.Start(ctx); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}
