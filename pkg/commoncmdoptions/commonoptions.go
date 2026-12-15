/*
Copyright 2026 Red Hat, Inc.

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
package commoncmdoptions

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/go-logr/logr"
	configv1 "github.com/openshift/api/config/v1"
	"github.com/spf13/pflag"
	capiflags "sigs.k8s.io/cluster-api/util/flags"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	cliflag "k8s.io/component-base/cli/flag"
	"k8s.io/component-base/config"
	"k8s.io/component-base/config/options"
	"k8s.io/klog/v2"
	"k8s.io/klog/v2/textlogger"

	libgocrypto "github.com/openshift/library-go/pkg/crypto"

	"github.com/openshift/cluster-capi-operator/pkg/controllers"
)

// The default durations for the leader election operations.
//
//nolint:gochecknoglobals
var (
	// LeaseDuration is the default duration for the leader election lease.
	LeaseDuration = metav1.Duration{Duration: 137 * time.Second}
	// RenewDeadline is the default duration for the leader renewal.
	RenewDeadline = metav1.Duration{Duration: 107 * time.Second}
	// RetryPeriod is the default duration for the leader election retrial.
	RetryPeriod = metav1.Duration{Duration: 26 * time.Second}
)

// OperatorConfig contains configuration options common to all CAPI operator managers.
type OperatorConfig struct {
	CAPINamespace     *string
	MAPINamespace     *string
	OperatorNamespace *string

	// TLSOptions are the TLS options functions used by the manager. The base
	// profile is resolved from the cluster TLS configuration by
	// resolveTLSProfile, taking the APIServer TLS adherence policy into
	// account, and can be overridden on the command line. Metrics and webhooks
	// will use these.
	TLSOptions []func(config *tls.Config)

	managerName string
}

// InitOperatorConfig configures command line flags for options common to all managers.
//
//nolint:funlen
func InitOperatorConfig(ctx context.Context, cfg *rest.Config, scheme *runtime.Scheme, managerName, defaultManagerNamespace string, extraFlags *flag.FlagSet) (
	logr.Logger, OperatorConfig, ctrl.Options,
	func(ctx context.Context, cancel context.CancelFunc, mgrOpts ctrl.Options) (ctrl.Manager, error),
	error,
) {
	// Note that we're using a mixture of pflag and flag here, which is tricky
	// and confusing. The reasons for this are legacy, and because textlogger
	// initialises its flags with `flag` while other tools use `pflag`.

	// Go flags
	goflagset := flag.NewFlagSet("", flag.ContinueOnError)
	operatorConfig := OperatorConfig{
		CAPINamespace:     goflagset.String("capi-namespace", controllers.DefaultCAPINamespace, "The namespace where CAPI components are installed."),
		MAPINamespace:     goflagset.String("mapi-namespace", controllers.DefaultMAPINamespace, "The namespace where MAPI components are installed."),
		OperatorNamespace: goflagset.String("operator-namespace", controllers.DefaultOperatorNamespace, "The namespace where the operator will run."),

		managerName: managerName,
	}

	healthAddr := goflagset.String("health-addr", ":9440", "The address for health checking.")
	logToStderr := goflagset.Bool("logtostderr", true, "log to standard error instead of files")

	textLoggerConfig := textlogger.NewConfig()
	textLoggerConfig.AddFlags(goflagset)

	// pflags
	pflagset := pflag.NewFlagSet(managerName, pflag.ContinueOnError)

	capiManagerOptions := capiflags.ManagerOptions{}
	leaderElectionConfig := config.LeaderElectionConfiguration{
		LeaderElect:       true,
		LeaseDuration:     LeaseDuration,
		RenewDeadline:     RenewDeadline,
		RetryPeriod:       RetryPeriod,
		ResourceName:      managerName + "-leader",
		ResourceNamespace: defaultManagerNamespace,
	}

	capiflags.AddManagerOptions(pflagset, &capiManagerOptions)
	// TODO: Use capiflags for curve preference flag registration, parsing, and TLS options once CAPI is updated to v1.14.2+.
	tlsCurvePreferences := pflagset.Int32Slice("tls-curve-preferences", nil, "Comma-separated list of TLS curve preferences as numeric Go crypto/tls CurveID values. Overrides the cluster TLS profile groups.")
	options.BindLeaderElectionFlags(&leaderElectionConfig, pflagset)

	// Add goflags to pflagset
	pflagset.AddGoFlagSet(goflagset)

	if extraFlags != nil {
		pflagset.AddGoFlagSet(extraFlags)
	}

	if err := pflagset.Parse(os.Args[1:]); err != nil {
		// Flags were not parsed; use default textlogger config defaults.
		log := textlogger.NewLogger(textlogger.NewConfig()).WithName(managerName)
		return log, OperatorConfig{}, ctrl.Options{}, nil, fmt.Errorf("failed to parse flags: %w", err)
	}

	if logToStderr != nil {
		klog.LogToStderr(*logToStderr)
	}

	log := textlogger.NewLogger(textLoggerConfig).WithName(managerName)
	ctrl.SetLogger(log)

	clusterTLSProfileSpec, setupSecurityProfileWatcher, err := resolveTLSProfile(ctx, cfg, scheme, log)
	if err != nil {
		return log, OperatorConfig{}, ctrl.Options{}, nil, fmt.Errorf("unable to resolve cluster TLS profile: %w", err)
	}

	// Use the cluster-wide default TLS profile for fields not overridden
	// on the command line. Production
	// deployments are expected to omit these flags and use the cluster-wide
	// default.
	if !pflagset.Changed("tls-min-version") {
		capiManagerOptions.TLSMinVersion = libgocrypto.TLSVersionToNameOrDie(libgocrypto.TLSVersionOrDie(string(clusterTLSProfileSpec.MinTLSVersion)))
	}

	if !pflagset.Changed("tls-cipher-suites") {
		capiManagerOptions.TLSCipherSuites = libgocrypto.OpenSSLToIANACipherSuites(clusterTLSProfileSpec.Ciphers)
	}

	if !pflagset.Changed("tls-curve-preferences") {
		var unsupported []configv1.TLSGroup

		*tlsCurvePreferences, unsupported = libgocrypto.TLSGroupsToCurvePreferences(clusterTLSProfileSpec.Groups)
		if len(unsupported) > 0 {
			log.Info("Unsupported TLS groups will be ignored", "groups", unsupported)
		}
	}

	curves, err := cliflag.TLSCurvePreferences(*tlsCurvePreferences)
	if err != nil {
		return log, OperatorConfig{}, ctrl.Options{}, nil, fmt.Errorf("invalid TLS curve preferences: %w", err)
	}

	tlsOptions, diagnosticsOpts, err := capiflags.GetManagerOptions(capiManagerOptions)
	if err != nil {
		return log, OperatorConfig{}, ctrl.Options{}, nil, fmt.Errorf("unable to get CAPI manager options: %w", err)
	}

	log.Info("Cluster TLS profile spec", "min_version", clusterTLSProfileSpec.MinTLSVersion, "ciphers", strings.Join(clusterTLSProfileSpec.Ciphers, ","))
	log.Info("Operator TLS options", "min_version", capiManagerOptions.TLSMinVersion, "ciphers", strings.Join(capiManagerOptions.TLSCipherSuites, ","))
	log.Info("Operator TLS curve preferences", "curves", curves)

	tlsOptions = append(tlsOptions, func(cfg *tls.Config) {
		cfg.CurvePreferences = curves
	})
	diagnosticsOpts.TLSOpts = tlsOptions
	operatorConfig.TLSOptions = tlsOptions

	return log, operatorConfig, ctrl.Options{
		Metrics:                       *diagnosticsOpts,
		HealthProbeBindAddress:        *healthAddr,
		LeaderElectionNamespace:       leaderElectionConfig.ResourceNamespace,
		LeaderElection:                leaderElectionConfig.LeaderElect,
		LeaderElectionReleaseOnCancel: true,
		LeaseDuration:                 &leaderElectionConfig.LeaseDuration.Duration,
		LeaderElectionID:              leaderElectionConfig.ResourceName,
		RetryPeriod:                   &leaderElectionConfig.RetryPeriod.Duration,
		RenewDeadline:                 &leaderElectionConfig.RenewDeadline.Duration,
		Scheme:                        scheme,
		Logger:                        log,
	}, initManager(cfg, setupSecurityProfileWatcher), nil
}

func initManager(cfg *rest.Config, securityProfileWatcher func(ctrl.Manager, context.CancelFunc) error) func(ctx context.Context, cancel context.CancelFunc, mgrOpts ctrl.Options) (ctrl.Manager, error) {
	return func(ctx context.Context, cancel context.CancelFunc, mgrOpts ctrl.Options) (ctrl.Manager, error) {
		mgr, err := ctrl.NewManager(cfg, mgrOpts)
		if err != nil {
			return nil, fmt.Errorf("unable to create manager: %w", err)
		}

		if err := errors.Join(
			mgr.AddHealthzCheck("health", healthz.Ping),
			mgr.AddReadyzCheck("check", healthz.Ping),
		); err != nil {
			return nil, fmt.Errorf("unable to add common checks: %w", err)
		}

		if err := securityProfileWatcher(mgr, cancel); err != nil {
			return nil, fmt.Errorf("unable to set up security profile watcher: %w", err)
		}

		return mgr, nil
	}
}
