// Copyright 2024 The Carvel Authors.
// SPDX-License-Identifier: Apache-2.0

package main

// Based on https://github.com/kubernetes-sigs/controller-runtime/blob/8f633b179e1c704a6e40440b528252f147a3362a/examples/builtins/main.go

import (
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	sgv1alpha1 "carvel.dev/secretgen-controller/pkg/apis/secretgen/v1alpha1"
	sg2v1alpha1 "carvel.dev/secretgen-controller/pkg/apis/secretgen2/v1alpha1"
	sgclient "carvel.dev/secretgen-controller/pkg/client/clientset/versioned"
	"carvel.dev/secretgen-controller/pkg/generator"
	"carvel.dev/secretgen-controller/pkg/satoken"
	"carvel.dev/secretgen-controller/pkg/sharing"
	"carvel.dev/secretgen-controller/pkg/tracker"
	"github.com/go-logr/logr"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	_ "k8s.io/client-go/plugin/pkg/client/auth/gcp"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/manager/signals"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

var (
	// Version of secretgen-controller is set via ldflags at build-time from most recent git tag
	Version = "develop"

	log                      = logf.Log.WithName("sg")
	ctrlNamespace            = ""
	metricsBindAddress       = ""
	secretTemplateSyncPeriod = generator.DefaultSecretTemplateSyncPeriod
)

// bindFlags registers the controller's command-line flags on fs.
func bindFlags(fs *flag.FlagSet) {
	fs.StringVar(&ctrlNamespace, "namespace", "", "Namespace to watch (must be lowercase RFC 1123 DNS label)")
	fs.StringVar(&metricsBindAddress, "metrics-bind-address", ":8080", "Address for metrics server. If 0, then metrics server doesnt listen on any port.")
	fs.DurationVar(&secretTemplateSyncPeriod, "secret-template-sync-period", generator.DefaultSecretTemplateSyncPeriod,
		"How often to re-evaluate SecretTemplates that read their inputs with a service account. Those inputs are not watched, so this bounds how long an input change takes to reach the generated Secret (e.g. 30s, 5m).")
}

func validateSyncPeriod(d time.Duration) error {
	if d <= 0 {
		return fmt.Errorf("must be greater than 0, got %s", d)
	}
	return nil
}

func main() {
	bindFlags(flag.CommandLine)
	flag.Parse()

	logf.SetLogger(zap.New(zap.UseDevMode(false)))
	entryLog := log.WithName("entrypoint")

	var err error
	ctrlNamespace, err = normalizeNamespace(ctrlNamespace)
	exitIfErr(entryLog, "invalid namespace flag", err)
	exitIfErr(entryLog, "invalid secret-template-sync-period flag", validateSyncPeriod(secretTemplateSyncPeriod))

	entryLog.Info("secretgen-controller", "version", Version)

	entryLog.Info("setting up manager")
	restConfig := config.GetConfigOrDie()

	// Register sg API types so they can be watched
	sgv1alpha1.AddToScheme(scheme.Scheme)
	sg2v1alpha1.AddToScheme(scheme.Scheme)

	mgrOpts := manager.Options{
		Metrics: metricsserver.Options{
			BindAddress: metricsBindAddress,
		},
	}
	if ctrlNamespace != "" {
		mgrOpts.Cache = cache.Options{
			DefaultNamespaces: map[string]cache.Config{ctrlNamespace: {}},
		}
	}
	mgr, err := manager.New(restConfig, mgrOpts)
	exitIfErr(entryLog, "unable to set up controller manager", err)

	entryLog.Info("setting up controllers")

	coreClient, err := kubernetes.NewForConfig(restConfig)
	exitIfErr(entryLog, "building core client", err)

	sgClient, err := sgclient.NewForConfig(restConfig)
	exitIfErr(entryLog, "building secretgen client", err)

	certReconciler := generator.NewCertificateReconciler(sgClient, coreClient, log.WithName("cert"))
	exitIfErr(entryLog, "registering", registerCtrl("cert", mgr, certReconciler))

	passwordReconciler := generator.NewPasswordReconciler(sgClient, coreClient, log.WithName("password"))
	exitIfErr(entryLog, "registering", registerCtrl("password", mgr, passwordReconciler))

	rsaKeyReconciler := generator.NewRSAKeyReconciler(sgClient, coreClient, log.WithName("rsakey"))
	exitIfErr(entryLog, "registering", registerCtrl("rsakey", mgr, rsaKeyReconciler))

	sshKeyReconciler := generator.NewSSHKeyReconciler(sgClient, coreClient, log.WithName("sshkey"))
	exitIfErr(entryLog, "registering", registerCtrl("sshkey", mgr, sshKeyReconciler))

	saLoader := generator.NewServiceAccountLoader(satoken.NewManager(coreClient, log.WithName("template")))

	// Set SecretTemplate's maximum exponential to reduce reconcile time for inputresource errors
	rateLimiter := workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](100*time.Millisecond, 120*time.Second)
	secretTemplateReconciler := generator.NewSecretTemplateReconciler(mgr.GetClient(), saLoader, tracker.NewTracker(), log.WithName("template"),
		generator.WithSyncPeriod(secretTemplateSyncPeriod))
	exitIfErr(entryLog, "registering", registerCtrlWithRateLimiter("template", mgr, secretTemplateReconciler, rateLimiter))

	{
		secretExports := sharing.NewSecretExportsWarmedUp(
			sharing.NewSecretExports(mgr.GetClient(), log.WithName("secretexports")))

		secretExportReconciler := sharing.NewSecretExportReconciler(
			mgr.GetClient(), secretExports, log.WithName("secexp"))
		secretExports.WarmUpFunc = secretExportReconciler.WarmUp
		exitIfErr(entryLog, "registering", registerCtrl("secexp", mgr, secretExportReconciler))

		secretImportReconciler := sharing.NewSecretImportReconciler(
			mgr.GetClient(), secretExports, log.WithName("secimp"))
		exitIfErr(entryLog, "registering", registerCtrl("secimp", mgr, secretImportReconciler))

		secretReconciler := sharing.NewSecretReconciler(
			mgr.GetClient(), secretExports, log.WithName("secret"))
		exitIfErr(entryLog, "registering", registerCtrl("secret", mgr, secretReconciler))
	}

	entryLog.Info("starting manager")

	err = mgr.Start(signals.SetupSignalHandler())
	exitIfErr(entryLog, "unable to run manager", err)
}

type reconcilerWithWatches interface {
	reconcile.Reconciler
	AttachWatches(controller.Controller, manager.Manager) error
}

func registerCtrl(desc string, mgr manager.Manager, reconciler reconcilerWithWatches) error {
	return registerCtrlWithRateLimiter(desc, mgr, reconciler, workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
}

func registerCtrlWithRateLimiter(desc string, mgr manager.Manager, reconciler reconcilerWithWatches, rl workqueue.TypedRateLimiter[reconcile.Request]) error {
	ctrlName := "sg-" + desc

	ctrlOpts := controller.Options{
		Reconciler: reconciler,
		// Default MaxConcurrentReconciles is 1. Keeping at that
		// since we are not doing anything that we need to parallelize for.

		RateLimiter: rl,
	}

	ctrl, err := controller.New(ctrlName, mgr, ctrlOpts)
	if err != nil {
		return fmt.Errorf("%s: unable to set up: %s", ctrlName, err)
	}

	err = reconciler.AttachWatches(ctrl, mgr)
	if err != nil {
		return fmt.Errorf("%s: unable to attach watches: %s", ctrlName, err)
	}

	return nil
}

// normalizeNamespace validates the operator-supplied namespace. Namespace names are
// RFC 1123 labels (always lowercase); the cache keys its namespaces by exact string,
// so a mixed-case value would fail to watch anything. It returns an error if the
// namespace is not lowercase after trimming whitespace.
func normalizeNamespace(ns string) (string, error) {
	trimmed := strings.TrimSpace(ns)
	if trimmed == "" {
		return "", nil
	}
	if trimmed != strings.ToLower(trimmed) {
		return "", fmt.Errorf("namespace must be lowercase (RFC 1123 DNS label), got '%s'", trimmed)
	}
	return trimmed, nil
}

func exitIfErr(entryLog logr.Logger, desc string, err error) {
	if err != nil {
		entryLog.Error(err, desc)
		os.Exit(1)
	}
}
