/*
Copyright 2021.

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
	"flag"
	"os"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/giantswarm/capa-iam-operator/v3/controllers"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	_ = clientgoscheme.AddToScheme(scheme)
}

func main() {
	var metricsAddr string
	var enableLeaderElection bool
	var probeAddr string
	var sweepInterval time.Duration
	var legacyRoleCleanup string
	var legacyRoleCleanupInterval time.Duration
	var legacyRoleMinUnusedAge time.Duration
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.DurationVar(&sweepInterval, "sweep-interval", 10*time.Minute,
		"Time between two sweeps that remove the operator's finalizers.")
	flag.StringVar(&legacyRoleCleanup, "legacy-role-cleanup", string(controllers.LegacyRoleCleanupDryRun),
		"What to do with the legacy control-plane and nodes roles created before release v34: "+
			"off, dry-run (only log them) or delete.")
	flag.DurationVar(&legacyRoleCleanupInterval, "legacy-role-cleanup-interval", time.Hour,
		"Time between two runs of the legacy role cleanup.")
	flag.DurationVar(&legacyRoleMinUnusedAge, "legacy-role-min-unused-age", 30*24*time.Hour,
		"Only delete legacy roles that AWS reports as unused for at least this long.")
	opts := zap.Options{
		Development: false,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	cleanupMode, err := controllers.ParseLegacyRoleCleanupMode(legacyRoleCleanup)
	if err != nil {
		setupLog.Error(err, "invalid flag")
		os.Exit(1)
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme: scheme,
		Metrics: metricsserver.Options{
			BindAddress: metricsAddr,
		},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "e3428bb4.giantswarm.io",
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	// The operator no longer manages IAM roles. It only removes the
	// finalizers earlier versions added, so that it can be uninstalled.
	if err := mgr.Add(&controllers.FinalizerRemover{
		Client:   mgr.GetClient(),
		Reader:   mgr.GetAPIReader(),
		Interval: sweepInterval,
		Kinds:    controllers.FinalizedKinds,
	}); err != nil {
		setupLog.Error(err, "unable to add finalizer remover")
		os.Exit(1)
	}

	if err := mgr.Add(&controllers.LegacyRoleCleaner{
		Reader:           mgr.GetAPIReader(),
		IAMClientFactory: newIAMClient,
		Mode:             cleanupMode,
		Interval:         legacyRoleCleanupInterval,
		MinUnusedAge:     legacyRoleMinUnusedAge,
	}); err != nil {
		setupLog.Error(err, "unable to add legacy role cleaner")
		os.Exit(1)
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

// newIAMClient returns an IAM client that assumes roleARN, the role of an
// AWSClusterRoleIdentity, using the operator's own credentials.
func newIAMClient(ctx context.Context, roleARN, region string) (controllers.IAMAPI, error) {
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(region))
	if err != nil {
		return nil, err
	}
	cfg.Credentials = aws.NewCredentialsCache(stscreds.NewAssumeRoleProvider(sts.NewFromConfig(cfg), roleARN))
	return iam.NewFromConfig(cfg), nil
}
