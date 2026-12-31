// Package main implements the TrueNAS CSI driver entry point.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"

	"github.com/fenio/tns-csi/pkg/driver"
	"github.com/fenio/tns-csi/pkg/metrics"
	"k8s.io/klog/v2"
)

// Build-time variables set via -ldflags.
var (
	version   = "dev"
	gitCommit = "unknown"
	buildDate = "unknown"
)

var (
	endpoint                  = flag.String("endpoint", "unix:///var/lib/kubelet/plugins/tns.csi.io/csi.sock", "CSI endpoint")
	nodeID                    = flag.String("node-id", "", "Node ID")
	driverName                = flag.String("driver-name", "tns.csi.io", "Name of the driver")
	apiURL                    = flag.String("api-url", "", "Storage system API URL (e.g., ws://10.10.20.100/api/v2.0/websocket)")
	apiKey                    = flag.String("api-key", "", "Storage system API key (prefer the "+truenasKeyEnvName+" environment variable: flag values are visible in the process list)")
	apiUsername               = flag.String("api-username", "", "TrueNAS user that owns the API key (or the "+truenasUsernameEnvName+" environment variable); when set the driver logs in with auth.login_ex")
	metricsAddr               = flag.String("metrics-addr", "", "Address to expose Prometheus metrics")
	skipTLSVerify             = flag.Bool("skip-tls-verify", false, "Skip TLS certificate verification (for self-signed certificates)")
	showVersion               = flag.Bool("show-version", false, "Show version and exit")
	debug                     = flag.Bool("debug", false, "Enable debug logging (equivalent to -v=4)")
	enableNVMeDiscovery       = flag.Bool("enable-nvme-discovery", false, "Run nvme discover before nvme connect (default: false, all connection params are known from volume context)")
	maxConcurrentNVMeConnects = flag.Int("max-concurrent-nvme-connects", 5, "Maximum number of concurrent NVMe-oF connect operations per node (limits kernel NVMe subsystem lock contention)")
	dashboardAddr             = flag.String("dashboard-addr", "", "Address for in-cluster web dashboard (e.g., ':2137', empty = disabled)")
	dashboardPool             = flag.String("dashboard-pool", "", "ZFS pool for unmanaged volume discovery in dashboard")
	clusterID                 = flag.String("cluster-id", "", "Unique identifier for this cluster (for multi-cluster TrueNAS sharing)")
	iscsiFencing              = flag.Bool("iscsi-fencing", false, "Restrict each iSCSI target to the nodes it is published to (requires attachRequired: true)")
	iscsiReplacementTimeout   = flag.Int("iscsi-replacement-timeout", 0, "Seconds an iSCSI session queues I/O while reconnecting before failing it (0 keeps the host's iscsiadm default)")
	nvmeCtrlLossTimeout       = flag.Int("nvme-ctrl-loss-tmo", 60, "Seconds an NVMe-oF controller keeps reconnecting before failing I/O (-1 retries forever)")
	sidecarGID                = flag.Int("sidecar-gid", 0, "Group the CSI sidecars run as: it may connect to the CSI socket and write to --registration-dir (0 = root only)")
	registrationDir           = flag.String("registration-dir", "", "Directory node-driver-registrar creates its socket in, handed to --sidecar-gid (empty = leave it alone)")
	maxResponseSizeMB         = flag.Int("max-response-size-mb", 10, "Maximum size in MiB of a single TrueNAS API response (WebSocket message); larger responses fail the call")
)

// truenasKeyEnvName holds the TrueNAS API key. Reading it from the environment keeps the
// secret out of the process command line (visible to every user on the node via ps
// and /proc/<pid>/cmdline), which passing --api-key=$(TNS_API_KEY) does not.
const truenasKeyEnvName = "TNS_API_KEY"

// truenasUsernameEnvName holds the TrueNAS user that owns the API key. The chart sets it
// from the secret's optional "username" key.
const truenasUsernameEnvName = "TNS_API_USERNAME"

// resolveAPIKey returns the API key from --api-key if set (backward compatibility),
// otherwise from the environment, with surrounding whitespace from secrets trimmed.
func resolveAPIKey(flagValue string, getenv func(string) string) string {
	return flagOrEnv(flagValue, truenasKeyEnvName, getenv)
}

// resolveAPIUsername returns the API key's owner from --api-username or the environment.
// Empty means the driver logs in with the legacy auth.login_with_api_key.
func resolveAPIUsername(flagValue string, getenv func(string) string) string {
	return flagOrEnv(flagValue, truenasUsernameEnvName, getenv)
}

func flagOrEnv(flagValue, envName string, getenv func(string) string) string {
	if v := strings.TrimSpace(flagValue); v != "" {
		return v
	}
	return strings.TrimSpace(getenv(envName))
}

func main() {
	klog.InitFlags(nil)
	flag.Parse()

	// Enable debug logging if --debug flag or DEBUG_CSI env var is set
	if *debug || os.Getenv("DEBUG_CSI") == "true" || os.Getenv("DEBUG_CSI") == "1" {
		if err := flag.Set("v", "4"); err != nil {
			klog.Warningf("Failed to set verbosity level: %v", err)
		}
	}

	if *showVersion {
		fmt.Printf("%s version: %s\n", *driverName, version)
		fmt.Printf("  Git commit: %s\n", gitCommit)
		fmt.Printf("  Build date: %s\n", buildDate)
		fmt.Printf("  Go version: %s\n", runtime.Version())
		fmt.Printf("  Platform:   %s/%s\n", runtime.GOOS, runtime.GOARCH)
		os.Exit(0)
	}

	if *nodeID == "" {
		klog.Fatal("Node ID must be provided")
	}

	if *apiURL == "" {
		klog.Fatal("Storage API URL must be provided")
	}

	resolvedAPIKey := resolveAPIKey(*apiKey, os.Getenv)
	if resolvedAPIKey == "" {
		klog.Fatalf("Storage API key must be provided via the %s environment variable or --api-key", truenasKeyEnvName)
	}
	resolvedAPIUsername := resolveAPIUsername(*apiUsername, os.Getenv)
	if resolvedAPIUsername == "" {
		klog.Warningf("No API username set, so the driver logs in with auth.login_with_api_key, which TrueNAS 27 "+
			"deprecates and plans to remove. Set %s, --api-username or the chart's truenas.username to the user "+
			"that owns the API key to log in with auth.login_ex.", truenasUsernameEnvName)
	}

	// Set version info for metrics endpoint
	metrics.SetVersionInfo(version, gitCommit, buildDate)

	klog.Infof("Starting TNS CSI Driver %s (commit: %s, built: %s)", version, gitCommit, buildDate)
	klog.V(4).Infof("Driver: %s", *driverName)
	klog.V(4).Infof("Node ID: %s", *nodeID)

	if *iscsiReplacementTimeout < 0 || *nvmeCtrlLossTimeout < -1 {
		klog.Fatalf("Invalid session timeouts: --iscsi-replacement-timeout must be >= 0 and --nvme-ctrl-loss-tmo >= -1")
	}

	if *sidecarGID < 0 {
		klog.Fatalf("Invalid --sidecar-gid %d: must be >= 0", *sidecarGID)
	}

	drv, err := driver.NewDriver(driver.Config{
		DriverName:                *driverName,
		Version:                   version,
		NodeID:                    *nodeID,
		Endpoint:                  *endpoint,
		APIURL:                    *apiURL,
		APIKey:                    resolvedAPIKey,
		APIUsername:               resolvedAPIUsername,
		MetricsAddr:               *metricsAddr,
		SkipTLSVerify:             *skipTLSVerify,
		EnableNVMeDiscovery:       *enableNVMeDiscovery,
		MaxConcurrentNVMeConnects: *maxConcurrentNVMeConnects,
		DashboardAddr:             *dashboardAddr,
		DashboardPool:             *dashboardPool,
		ClusterID:                 *clusterID,
		MaxResponseSizeMB:         *maxResponseSizeMB,
		ISCSIFencing:              *iscsiFencing,
		ISCSIReplacementTimeout:   *iscsiReplacementTimeout,
		NVMeCtrlLossTimeout:       *nvmeCtrlLossTimeout,
		SidecarGID:                *sidecarGID,
		RegistrationDir:           *registrationDir,
	})
	if err != nil {
		klog.Fatalf("Failed to create driver: %v", err)
	}

	// Run until the server fails or the pod is asked to stop. On SIGTERM (pod deletion,
	// rolling update) stop accepting RPCs and let in-flight ones finish, bounded, instead
	// of exiting mid-operation.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	runErr := make(chan error, 1)
	go func() { runErr <- drv.Run() }()

	select {
	case err := <-runErr:
		if err != nil {
			klog.Fatalf("Failed to run driver: %v", err)
		}
	case <-ctx.Done():
		klog.Info("Received termination signal, shutting down")
		drv.Stop()
		// Serve returns nil after a graceful stop, so an error here is a real failure.
		if err := <-runErr; err != nil {
			klog.Errorf("Driver stopped with error: %v", err)
		}
	}
}
