/*
Copyright 2026.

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
	"cmp"
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"math"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	agonesv1 "agones.dev/agones/pkg/apis/agones/v1"
	allocationv1 "agones.dev/agones/pkg/apis/allocation/v1"
	autoscalingv1 "agones.dev/agones/pkg/apis/autoscaling/v1"
	agonessdk "agones.dev/agones/sdks/go"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	spawnpointv1alpha1 "gitlab.sxcs.de/spawnpoint/spawnpoint/api/v1alpha1"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/api"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/controller"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/notify"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/sidecar"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/steam"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/tokenclaim"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/ui"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/verifier"
	"gitlab.sxcs.de/spawnpoint/spawnpoint/internal/versionwatch"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(spawnpointv1alpha1.AddToScheme(scheme))
	utilruntime.Must(snapshotv1.AddToScheme(scheme))
	utilruntime.Must(agonesv1.AddToScheme(scheme))
	utilruntime.Must(autoscalingv1.AddToScheme(scheme))
	utilruntime.Must(allocationv1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

// nolint:gocyclo
func main() {
	var metricsAddr string
	var metricsCertPath, metricsCertName, metricsCertKey string
	var webhookCertPath, webhookCertName, webhookCertKey string
	var webhookPort int
	var enableLeaderElection bool
	var probeAddr string
	var secureMetrics bool
	var enableHTTP2 bool
	var tlsOpts []func(*tls.Config)
	flag.StringVar(&metricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to. "+
		"Use :8443 for HTTPS or :8080 for HTTP, or leave as 0 to disable the metrics service.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.BoolVar(&secureMetrics, "metrics-secure", true,
		"If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.")
	flag.StringVar(&webhookCertPath, "webhook-cert-path", "", "The directory that contains the webhook certificate.")
	flag.StringVar(&webhookCertName, "webhook-cert-name", "tls.crt", "The name of the webhook certificate file.")
	flag.StringVar(&webhookCertKey, "webhook-cert-key", "tls.key", "The name of the webhook key file.")
	flag.IntVar(&webhookPort, "webhook-port", 9443, "Port the webhook server listens on. "+
		"Defaults to 9443. Set -1 to disable the webhook server.")
	flag.StringVar(&metricsCertPath, "metrics-cert-path", "",
		"The directory that contains the metrics server certificate.")
	flag.StringVar(&metricsCertName, "metrics-cert-name", "tls.crt", "The name of the metrics server certificate file.")
	flag.StringVar(&metricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	var role, namespace string
	flag.StringVar(&role, "role", roleController,
		"What this process runs: "+roleController+" (the manager), "+roleAPI+" (the REST API, spec §7), "+
			roleUI+" (read-only status page, spec §13), "+
			roleVersionWatcher+" (one version check, spec §6.4), "+
			controller.RoleBuildVerifier+" (RCON check in the build test pod, spec §6.3), "+
			controller.RoleRCONInit+" (RCON password init container of a game server pod, spec §9), "+
			controller.RoleSidecar+" (Agones SDK sidecar of a game server pod, spec §9), "+
			controller.RoleTokenClaim+" (GSLT init container of a game server pod, spec §9) or "+
			controller.RoleFakeCS2+" (fake game server for kind and tests).")
	flag.StringVar(&namespace, "namespace", controller.DefaultNamespace,
		"Game namespace (spec §5): the Spawnpoint resources and everything the controller manages (golden PVC, "+
			"build Jobs, snapshots, Fleets, GameServers, their Services and Secrets). Every role reads and writes "+
			"its managed objects there; the controller's cache covers only this namespace.")
	var releaseNamespace string
	flag.StringVar(&releaseNamespace, "release-namespace", os.Getenv(podNamespaceEnv),
		"Namespace Spawnpoint itself runs in (spec §3): controller leader election Lease, api Deployment the ui "+
			"checks. Defaults to $"+podNamespaceEnv+" (Downward API in the chart), empty means --namespace "+
			"(local runs against kind).")
	var buildCfg controller.BuildConfig
	var buildNodeSelector, buildTolerations, verifyNodeSelector, verifyTolerations, imagePullSecrets string
	var buildCPURequest, buildMemoryRequest, buildMemoryLimit, buildCPULimit string
	flag.StringVar(&buildCfg.GoldenPVC, "golden-pvc", controller.DefaultGoldenPVC, "Golden PVC the build Job updates.")
	flag.StringVar(&buildCfg.VolumeSnapshotClass, "volume-snapshot-class", controller.DefaultVolumeSnapshotClass,
		"VolumeSnapshotClass of the build snapshots.")
	flag.StringVar(&buildCfg.SteamCMDImage, "steamcmd-image", controller.DefaultSteamCMDImage,
		"Image of the build Job, pinned by digest or tag.")
	flag.StringVar(&buildCfg.DownloadScript, "build-download-script", "",
		"Shell snippet that replaces the steamcmd download in the build Job (tests and kind only). "+
			"The buildid check always runs afterwards.")
	flag.StringVar(&buildNodeSelector, "build-node-selector", "",
		"Node selector of the build Job's pod: key=value,... Empty by default: builds must not compete with "+
			"matches on the game server node.")
	flag.StringVar(&buildCPURequest, "build-cpu-request", controller.DefaultBuildCPURequest,
		"CPU request of the build container.")
	flag.StringVar(&buildMemoryRequest, "build-memory-request", controller.DefaultBuildMemoryRequest,
		"Memory request of the build container.")
	flag.StringVar(&buildMemoryLimit, "build-memory-limit", controller.DefaultBuildMemoryLimit,
		"Memory limit of the build container.")
	flag.StringVar(&buildCPULimit, "build-cpu-limit", "",
		"CPU limit of the build container. Empty (default) means no CPU limit: the download should not be throttled.")
	flag.StringVar(&verifyNodeSelector, "verify-node-selector", controller.DefaultVerifyNodeSelector,
		"Node selector of the verification test pod: key=value,... It must run on the game server node (CS2 needs AVX).")
	flag.StringVar(&verifyTolerations, "verify-tolerations", controller.DefaultVerifyTolerations,
		"Tolerations of the verification test pod: key[=value][:Effect],...")
	flag.StringVar(&imagePullSecrets, "image-pull-secrets", "",
		"Controller: Secrets (name,name,... in --namespace) the pods it creates with the Spawnpoint image get as "+
			"imagePullSecrets: the verification pod and the game server pods.")
	flag.StringVar(&buildTolerations, "build-tolerations", controller.DefaultBuildTolerations,
		"Tolerations of the build Job's pod: key[=value][:Effect],... "+
			"Empty by default (the Job stays off the tainted game server node).")
	flag.DurationVar(&buildCfg.JobDeadline, "build-job-deadline", controller.DefaultBuildJobDeadline,
		"activeDeadlineSeconds of the build Job.")
	flag.DurationVar(&buildCfg.SnapshotTimeout, "snapshot-timeout", controller.DefaultSnapshotTimeout,
		"How long a build snapshot may take to become ready before the build fails.")
	var verifyCPU, verifyMemory string
	flag.StringVar(&buildCfg.CS2Image, "cs2-image", controller.DefaultCS2Image,
		"Game server image of the build test pod, pinned by digest or tag. Must match the embedded entry.sh.")
	flag.StringVar(&buildCfg.SpawnpointImage, "spawnpoint-image", os.Getenv(controller.SpawnpointImageEnv),
		"Spawnpoint image for the verifier container of the build test pod, pinned by digest or tag. "+
			"Defaults to $"+controller.SpawnpointImageEnv+", which the manager Deployment sets to its own image.")
	flag.StringVar(&buildCfg.VerifyStorageClass, "verify-storage-class", controller.DefaultVerifyStorageClass,
		"StorageClass of the test pod's clone of the build snapshot.")
	flag.DurationVar(&buildCfg.VerifyTimeout, "verify-timeout", controller.DefaultVerifyTimeout,
		"How long the verification may take from entering Verifying before the build fails.")
	flag.StringVar(&verifyCPU, "verify-cpu", controller.DefaultVerifyCPU,
		"CPU request and limit of the test pod's game server container.")
	flag.StringVar(&verifyMemory, "verify-memory", controller.DefaultVerifyMemory,
		"Memory request and limit of the test pod's game server container.")
	flag.BoolVar(&buildCfg.VerifyFakeServer, "verify-fake-server", false,
		"Run the Spawnpoint image as a fake game server (role "+controller.RoleFakeCS2+") in the test pod "+
			"instead of CS2. Tests and kind only.")
	var fleetCfg controller.FleetConfig
	var fleetMaxReplicas int
	flag.StringVar(&fleetCfg.StorageClass, "fleet-storage-class", controller.DefaultFleetStorageClass,
		"StorageClass of the game server clones of the active build's snapshot.")
	flag.IntVar(&fleetMaxReplicas, "fleet-max-replicas", controller.DefaultFleetMaxReplicas,
		"maxReplicas of a template's FleetAutoscaler (raised to bufferSize and minReplicas if smaller).")
	flag.StringVar(&fleetCfg.AddressPool, "metallb-address-pool", controller.DefaultMetalLBAddressPool,
		"MetalLB address pool of the per-GameServer LoadBalancer Services.")
	flag.DurationVar(&fleetCfg.ServiceIPTimeout, "service-ip-timeout", controller.DefaultServiceIPTimeout,
		"How long a GameServer Service may wait for an IP before the template reports PoolExhausted.")
	var leaseRetention time.Duration
	flag.DurationVar(&leaseRetention, "lease-retention", controller.DefaultLeaseRetention,
		"How long Expired and Failed ServerLeases are kept after they ended before the controller deletes them. "+
			"0 keeps them until someone deletes them.")
	var buildRetentionKeep int
	var buildRetentionGrace time.Duration
	flag.IntVar(&buildRetentionKeep, "build-retention-keep", controller.DefaultBuildRetentionKeep,
		"Verified GameBuilds per game the build retention always keeps (spec §8), on top of the newest build, "+
			"active and promoted builds and builds GameServers still run. Older Verified and all Failed builds are "+
			"deleted with their VolumeSnapshot once --build-retention-grace has passed. 0 disables the retention.")
	flag.DurationVar(&buildRetentionGrace, "build-retention-grace", controller.DefaultBuildRetentionGrace,
		"How long a finished GameBuild stays after status.finishedAt before the build retention may delete it.")
	flag.BoolVar(&fleetCfg.FakeServer, "fleet-fake-server", false,
		"Run the Spawnpoint image as a fake game server (role "+controller.RoleFakeCS2+") in the fleets "+
			"instead of CS2. Tests and kind only.")
	var sidecarOpts sidecar.Options
	var passwordFile string
	flag.StringVar(&passwordFile, "rcon-password-file", "",
		"rcon-init, sidecar and fake game server: file with the RCON password (rcon-init writes it). "+
			"Default "+controller.RCONPasswordFile+" for rcon-init and sidecar.")
	flag.StringVar(&sidecarOpts.PublicIPFile, "public-ip-file", controller.PublicIPFile,
		"Sidecar: where to write the public IP of the GameServer's Service for cs2.")
	flag.DurationVar(&sidecarOpts.ReadyTimeout, "ready-timeout", 10*time.Minute,
		"Sidecar: how long the server may take to answer RCON status once the public IP is known.")
	var verifierOpts verifier.Options
	var fakeOpts verifier.FakeServerOptions
	var terminationLog string
	flag.StringVar(&verifierOpts.Address, "rcon-address", "127.0.0.1:27015", "Build verifier: RCON address of the server.")
	flag.DurationVar(&verifierOpts.Timeout, "rcon-timeout", 10*time.Minute,
		"Build verifier: how long to wait for the server to answer RCON version.")
	flag.StringVar(&terminationLog, "termination-log", "/dev/termination-log",
		"Build verifier: file for the result (the container's termination message).")
	flag.StringVar(&fakeOpts.Listen, "rcon-listen", ":27015", "Fake game server: RCON listen address.")
	flag.StringVar(&fakeOpts.InstallDir, "install-dir", "/home/steam/cs2-dedicated",
		"Fake game server: mount point of the game volume.")
	var watchOpts versionwatch.Options
	var appID int
	var game string
	flag.StringVar(&watchOpts.AppInfoFile, "app-info-file", "",
		"Version watcher: file with the output of steamcmd +app_info_print <app-id>.")
	flag.StringVar(&game, "game", string(spawnpointv1alpha1.GameCS2), "Version watcher: game of the GameBuild.")
	flag.IntVar(&appID, "app-id", 730, "Version watcher: Steam app ID.")
	flag.StringVar(&watchOpts.Branch, "branch", "public", "Version watcher: Steam branch to follow.")
	var apiOpts apiOptions
	flag.StringVar(&apiOpts.BindAddress, "api-bind-address", ":8080",
		"API: listen address of the REST API, /healthz, /readyz and /metrics.")
	flag.StringVar(&apiOpts.IssuerURL, "oidc-issuer-url", "",
		"API: OIDC issuer (Authentik application) whose discovery document and JWKS validate bearer tokens.")
	flag.StringVar(&apiOpts.Audience, "oidc-audience", "",
		"API: value the aud claim of a token must contain (client id of the Authentik provider for Spawnpoint).")
	flag.IntVar(&apiOpts.MaxEventStreams, "api-max-event-streams", api.DefaultMaxStreams,
		"API: maximum number of open SSE streams (GET /v1/events) of this replica; more are answered 503 with Retry-After.")
	flag.StringVar(&apiOpts.InternalBindAddress, "internal-bind-address", ":8082",
		"API: listen address of the internal endpoints (token claim, spec §7). Empty disables them.")
	flag.StringVar(&apiOpts.InternalAudience, "internal-audience", api.DefaultInternalAudience,
		"API: audience the projected ServiceAccount tokens of the internal endpoints must carry.")
	flag.StringVar(&apiOpts.GameServerServiceAccount, "gameserver-service-account", api.DefaultGameServerSA,
		"API: ServiceAccount of the game server pods in --namespace, the game namespace (Agones' SDK ServiceAccount).")
	var poolCfg controller.TokenPoolConfig
	var steamKeyFile, steamURL, steamToken string
	var steamAppID, poolMin, poolReserve, poolMax int
	flag.StringVar(&steamKeyFile, "steam-api-key-file", "",
		"Controller: file with the Steam Web API key (Secret spawnpoint-steam, key STEAM_API_KEY). Default: $"+steamKeyEnv+
			". Without a key the token pool does not run.")
	flag.StringVar(&steamURL, "steam-api-url", steam.DefaultBaseURL,
		"Controller: Steam Web API base URL (tests and kind only).")
	flag.IntVar(&steamAppID, "steam-app-id", controller.DefaultSteamAppID,
		"Controller: Steam app of the game server accounts.")
	flag.StringVar(&steamToken, "steam-token", string(spawnpointv1alpha1.SteamTokenRequired),
		"Controller: steamToken policy (required|disabled) of templates without their own (spec §5.1).")
	flag.IntVar(&poolMin, "steam-pool-min", 0, "Controller: minimum size of the token pool.")
	flag.IntVar(&poolReserve, "steam-pool-reserve", controller.DefaultPoolReserve,
		"Controller: accounts kept on top of the maximum number of concurrent servers.")
	flag.IntVar(&poolMax, "steam-pool-max", controller.DefaultPoolMax,
		"Controller: maximum size of the token pool (at most 1000).")
	flag.DurationVar(&poolCfg.ShrinkDelay, "steam-pool-shrink-delay", controller.DefaultPoolShrinkDelay,
		"Controller: how long an account stays above the pool's target before it is deleted.")
	flag.DurationVar(&poolCfg.SyncInterval, "steam-sync-interval", controller.DefaultSteamSyncInterval,
		"Controller: how often every account is compared with the Steam Web API (GetAccountList).")
	var versionCheckInterval time.Duration
	flag.DurationVar(&versionCheckInterval, "steam-version-check-interval", controller.DefaultSteamVersionCheckInterval,
		"Controller: how often the active build of every template is checked against Steam (ISteamApps/UpToDateCheck, "+
			"no key needed; GameBuild condition UpToDate). 0 turns the check off (offline LAN).")
	flag.StringVar(&fleetCfg.InternalAPIURL, "internal-api-url", controller.DefaultInternalAPIURL,
		"Controller, token-claim and sidecar: base URL of the api role's internal endpoints, as the game server pods "+
			"reach it: http://<api Service>.<release namespace>.svc.cluster.local:<port>.")
	var internalTokenFile, steamTokenFile string
	flag.StringVar(&internalTokenFile, "internal-token-file", controller.InternalTokenFile,
		"token-claim and sidecar: the projected ServiceAccount token (audience spawnpoint-internal).")
	flag.StringVar(&steamTokenFile, "steam-token-file", "",
		"token-claim (default "+controller.SteamTokenFile+") and fake game server: file with the GSLT.")
	var webhookCfg notify.Config
	var webhookSecretFile string
	flag.StringVar(&webhookCfg.URL, "webhook-url", "",
		"Controller: URL that receives the lease.* and build.* events (spec §7). Empty disables webhooks.")
	flag.StringVar(&webhookSecretFile, "webhook-secret-file", "",
		"Controller: file with the HMAC secret of the webhook signature. Default: $"+notify.SecretEnv+".")
	flag.DurationVar(&webhookCfg.GiveUp, "webhook-give-up", notify.DefaultGiveUp,
		"Controller: how long after a phase transition its webhook is retried before Spawnpoint gives up "+
			"(Warning event WebhookGaveUp, metric spawnpoint_webhook_failures_total).")
	uiOpts := bindUIFlags(flag.CommandLine)
	opts := zap.Options{
		Development: true,
		// Log lines go to stdout, which the cluster's log collector ships (spec §13).
		DestWriter: os.Stdout,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	// The containers the controller creates (verifier, rcon-init, sidecar, token-claim) get the
	// same --zap-* flags, so they log like the controller: JSON in the cluster (the chart sets
	// --zap-devel=false --zap-encoder=json), console output in local runs.
	var logArgs []string
	flag.Visit(func(f *flag.Flag) {
		if strings.HasPrefix(f.Name, "zap-") {
			logArgs = append(logArgs, "--"+f.Name+"="+f.Value.String())
		}
	})
	buildCfg.LogArgs = logArgs
	releaseNamespace = cmp.Or(releaseNamespace, namespace)

	switch role {
	case roleController:
	case roleAPI:
		apiOpts.Namespace = namespace
		os.Exit(runAPI(apiOpts))
	case roleUI:
		uiOpts.Config.Namespace = namespace
		uiOpts.Config.ReleaseNamespace = releaseNamespace
		os.Exit(runUI(*uiOpts))
	case controller.RoleBuildVerifier:
		verifierOpts.Password = os.Getenv(verifier.PasswordEnv)
		os.Exit(runBuildVerifier(verifierOpts, terminationLog))
	case controller.RoleFakeCS2:
		fakeOpts.Password = os.Getenv(verifier.PasswordEnv)
		fakeOpts.PasswordFile = passwordFile
		fakeOpts.AppID = appID
		fakeOpts.SteamTokenFile = steamTokenFile
		os.Exit(runFakeCS2(fakeOpts))
	case controller.RoleRCONInit:
		os.Exit(runRCONInit(cmp.Or(passwordFile, controller.RCONPasswordFile)))
	case controller.RoleTokenClaim:
		os.Exit(runTokenClaim(tokenclaim.Options{
			APIURL:                  fleetCfg.InternalAPIURL,
			ServiceAccountTokenFile: internalTokenFile,
			GameServer:              os.Getenv(controller.GameServerNameEnv),
			TokenFile:               cmp.Or(steamTokenFile, controller.SteamTokenFile),
		}))
	case controller.RoleSidecar:
		sidecarOpts.RCONAddress = verifierOpts.Address
		sidecarOpts.PasswordFile = cmp.Or(passwordFile, controller.RCONPasswordFile)
		os.Exit(runSidecar(sidecarOpts, &sidecar.HTTPStore{APIURL: fleetCfg.InternalAPIURL, TokenFile: internalTokenFile}))
	case roleVersionWatcher:
		watchOpts.Namespace = namespace
		watchOpts.Game = spawnpointv1alpha1.Game(game)
		watchOpts.AppID = int32(appID) //nolint:gosec // Steam app IDs are small positive numbers
		os.Exit(runVersionWatcher(watchOpts))
	default:
		setupLog.Info("Unknown role", "role", role)
		os.Exit(2)
	}

	var err error
	if buildCfg.NodeSelector, err = controller.ParseNodeSelector(buildNodeSelector); err != nil {
		setupLog.Error(err, "Invalid --build-node-selector")
		os.Exit(2)
	}
	if buildCfg.ImagePullSecrets, err = controller.ParseImagePullSecrets(imagePullSecrets); err != nil {
		setupLog.Error(err, "Invalid --image-pull-secrets")
		os.Exit(2)
	}
	if buildCfg.Tolerations, err = controller.ParseTolerations(buildTolerations); err != nil {
		setupLog.Error(err, "Invalid --build-tolerations")
		os.Exit(2)
	}
	if buildCfg.VerifyNodeSelector, err = controller.ParseNodeSelector(verifyNodeSelector); err != nil {
		setupLog.Error(err, "Invalid --verify-node-selector")
		os.Exit(2)
	}
	if buildCfg.VerifyTolerations, err = controller.ParseTolerations(verifyTolerations); err != nil {
		setupLog.Error(err, "Invalid --verify-tolerations")
		os.Exit(2)
	}
	for _, q := range []struct {
		flag, value string
		dst         *resource.Quantity
		optional    bool
	}{
		{"build-cpu-request", buildCPURequest, &buildCfg.BuildCPURequest, false},
		{"build-memory-request", buildMemoryRequest, &buildCfg.BuildMemoryRequest, false},
		{"build-memory-limit", buildMemoryLimit, &buildCfg.BuildMemoryLimit, false},
		{"build-cpu-limit", buildCPULimit, &buildCfg.BuildCPULimit, true},
	} {
		if q.optional && q.value == "" {
			continue
		}
		if *q.dst, err = resource.ParseQuantity(q.value); err != nil {
			setupLog.Error(err, "Invalid --"+q.flag)
			os.Exit(2)
		}
	}
	if buildCfg.VerifyCPU, err = resource.ParseQuantity(verifyCPU); err != nil {
		setupLog.Error(err, "Invalid --verify-cpu")
		os.Exit(2)
	}
	if buildCfg.VerifyMemory, err = resource.ParseQuantity(verifyMemory); err != nil {
		setupLog.Error(err, "Invalid --verify-memory")
		os.Exit(2)
	}
	if err := buildCfg.Validate(); err != nil {
		setupLog.Error(err, "Invalid build configuration")
		os.Exit(2)
	}
	fleetCfg.GoldenPVC = buildCfg.GoldenPVC
	fleetCfg.CS2Image = buildCfg.CS2Image
	fleetCfg.SpawnpointImage = buildCfg.SpawnpointImage
	fleetCfg.ImagePullSecrets = buildCfg.ImagePullSecrets
	fleetCfg.LogArgs = buildCfg.LogArgs
	fleetCfg.MaxReplicas = int32(min(fleetMaxReplicas, math.MaxInt32)) //nolint:gosec // bounded above
	fleetCfg.SteamToken = spawnpointv1alpha1.SteamTokenPolicy(steamToken)
	if err := fleetCfg.Validate(); err != nil {
		setupLog.Error(err, "Invalid fleet configuration")
		os.Exit(2)
	}
	if buildRetentionKeep < 0 || buildRetentionGrace < 0 {
		setupLog.Info("Invalid build retention: --build-retention-keep and --build-retention-grace must not be negative")
		os.Exit(2)
	}
	if webhookCfg.URL != "" {
		if webhookCfg.Secret, err = notify.LoadSecret(webhookSecretFile); err != nil {
			setupLog.Error(err, "Invalid --webhook-secret-file")
			os.Exit(2)
		}
	}
	poolCfg.AppID = int32(min(max(steamAppID, 0), math.MaxInt32))                   //nolint:gosec // bounded
	poolCfg.Min = int32(min(max(poolMin, -1), controller.MaxSteamAccounts+1))       //nolint:gosec // bounded
	poolCfg.Reserve = int32(min(max(poolReserve, -1), controller.MaxSteamAccounts)) //nolint:gosec // bounded
	poolCfg.Max = int32(min(max(poolMax, 0), controller.MaxSteamAccounts+1))        //nolint:gosec // bounded
	poolCfg.FleetMaxReplicas = fleetCfg.MaxReplicas
	poolCfg.SteamToken = fleetCfg.SteamToken
	if err := poolCfg.Validate(); err != nil {
		setupLog.Error(err, "Invalid token pool configuration")
		os.Exit(2)
	}
	steamKey, err := loadSteamKey(steamKeyFile)
	if err != nil {
		setupLog.Error(err, "Invalid --steam-api-key-file")
		os.Exit(2)
	}
	var steamClient *steam.Client
	if steamKey != "" {
		if steamClient, err = steam.New(steam.Config{BaseURL: steamURL, Key: steamKey}); err != nil {
			setupLog.Error(err, "Invalid Steam Web API configuration")
			os.Exit(2)
		}
		setupLog.Info("Steam token pool enabled", "steamApiUrl", steamURL, "appId", poolCfg.AppID,
			"min", poolCfg.Min, "reserve", poolCfg.Reserve, "max", poolCfg.Max, "defaultSteamToken", fleetCfg.SteamToken)
	} else {
		setupLog.Info("Steam token pool disabled (no Steam Web API key); servers with steamToken required wait for a token",
			"defaultSteamToken", fleetCfg.SteamToken)
	}
	notifier, err := notify.New(webhookCfg)
	if err != nil {
		setupLog.Error(err, "Invalid webhook configuration")
		os.Exit(2)
	}
	if notifier.Enabled() {
		setupLog.Info("Webhooks enabled", "url", webhookCfg.URL, "giveUp", notifier.GiveUpAfter())
	} else {
		setupLog.Info("Webhooks disabled (no --webhook-url)")
	}

	// if the enable-http2 flag is false (the default), http/2 should be disabled
	// due to its vulnerabilities. More specifically, disabling http/2 will
	// prevent from being vulnerable to the HTTP/2 Stream Cancellation and
	// Rapid Reset CVEs. For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("Disabling HTTP/2")
		c.NextProtos = []string{"http/1.1"}
	}

	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	// Initial webhook TLS options
	webhookTLSOpts := tlsOpts
	webhookServerOptions := webhook.Options{
		TLSOpts: webhookTLSOpts,
		Port:    webhookPort,
	}

	if len(webhookCertPath) > 0 {
		setupLog.Info("Initializing webhook certificate watcher using provided certificates",
			"webhook-cert-path", webhookCertPath, "webhook-cert-name", webhookCertName, "webhook-cert-key", webhookCertKey)

		webhookServerOptions.CertDir = webhookCertPath
		webhookServerOptions.CertName = webhookCertName
		webhookServerOptions.KeyName = webhookCertKey
	}

	webhookServer := webhook.NewServer(webhookServerOptions)

	// Metrics endpoint is enabled in 'config/default/kustomization.yaml'. The Metrics options configure the server.
	// More info:
	// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.25.0/pkg/metrics/server
	// - https://book.kubebuilder.io/reference/metrics.html
	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       tlsOpts,
	}

	if secureMetrics {
		// FilterProvider is used to protect the metrics endpoint with authn/authz.
		// These configurations ensure that only authorized users and service accounts
		// can access the metrics endpoint. The RBAC are configured in 'config/rbac/kustomization.yaml'. More info:
		// https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.25.0/pkg/metrics/filters#WithAuthenticationAndAuthorization
		metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	// If the certificate is not specified, controller-runtime will automatically
	// generate self-signed certificates for the metrics server. While convenient for development and testing,
	// this setup is not recommended for production.
	//
	// TODO(user): If you enable certManager, uncomment the following lines:
	// - [METRICS-WITH-CERTS] at config/default/kustomization.yaml to generate and use certificates
	// managed by cert-manager for the metrics server.
	// - [PROMETHEUS-WITH-CERTS] at config/prometheus/kustomization.yaml for TLS certification.
	if len(metricsCertPath) > 0 {
		setupLog.Info("Initializing metrics certificate watcher using provided certificates",
			"metrics-cert-path", metricsCertPath, "metrics-cert-name", metricsCertName, "metrics-cert-key", metricsCertKey)

		metricsServerOptions.CertDir = metricsCertPath
		metricsServerOptions.CertName = metricsCertName
		metricsServerOptions.KeyName = metricsCertKey
	}

	mgrOpts := ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsServerOptions,
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       leaderElectionID,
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
	}
	setNamespaces(&mgrOpts, namespace, releaseNamespace)
	setupLog.Info("Namespaces", "game", namespace, "release", releaseNamespace)
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), mgrOpts)
	if err != nil {
		setupLog.Error(err, "Failed to start manager")
		os.Exit(1)
	}

	if err := (&controller.GameBuildReconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		Scheme:    mgr.GetScheme(),
		Recorder:  mgr.GetEventRecorder("gamebuild-controller"),
		Config:    buildCfg,
		Notifier:  notifier,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "gamebuild")
		os.Exit(1)
	}
	if buildRetentionKeep > 0 {
		if err := (&controller.BuildRetentionReconciler{
			Client:    mgr.GetClient(),
			APIReader: mgr.GetAPIReader(),
			Recorder:  mgr.GetEventRecorder("buildretention-controller"),
			Keep:      buildRetentionKeep,
			Grace:     buildRetentionGrace,
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "Failed to create controller", "controller", "buildretention")
			os.Exit(1)
		}
		setupLog.Info("Build retention enabled", "keep", buildRetentionKeep, "grace", buildRetentionGrace)
	} else {
		setupLog.Info("Build retention disabled (--build-retention-keep=0)")
	}
	if err := (&controller.ServerTemplateReconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		Scheme:    mgr.GetScheme(),
		Recorder:  mgr.GetEventRecorder("servertemplate-controller"),
		Config:    fleetCfg,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "servertemplate")
		os.Exit(1)
	}
	if err := (&controller.ServerLeaseReconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		Scheme:    mgr.GetScheme(),
		Recorder:  mgr.GetEventRecorder("serverlease-controller"),
		Allocator: &controller.GameServerAllocator{Client: mgr.GetClient()},
		Retention: leaseRetention,
		Notifier:  notifier,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "serverlease")
		os.Exit(1)
	}
	if err := controller.RegisterLeaseMetrics(mgr.GetClient(), namespace); err != nil {
		setupLog.Error(err, "Failed to register lease metrics")
		os.Exit(1)
	}
	if steamClient != nil {
		if err := (&controller.SteamServerAccountReconciler{
			Client:    mgr.GetClient(),
			APIReader: mgr.GetAPIReader(),
			Scheme:    mgr.GetScheme(),
			Recorder:  mgr.GetEventRecorder("steamserveraccount-controller"),
			Steam:     steamClient,
			Config:    poolCfg,
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "Failed to create controller", "controller", "steamserveraccount")
			os.Exit(1)
		}
	}
	if err := controller.RegisterSteamAccountMetrics(mgr.GetClient(), namespace); err != nil {
		setupLog.Error(err, "Failed to register Steam account metrics")
		os.Exit(1)
	}
	if err := controller.RegisterTemplateMetrics(mgr.GetClient(), namespace, fleetCfg.MaxReplicas); err != nil {
		setupLog.Error(err, "Failed to register template and build metrics")
		os.Exit(1)
	}
	if err := controller.RegisterVersionWatcherMetrics(mgr.GetAPIReader(), namespace); err != nil {
		setupLog.Error(err, "Failed to register version watcher metrics")
		os.Exit(1)
	}
	if versionCheckInterval > 0 {
		checker, err := steam.NewVersionChecker(steamURL, nil)
		if err != nil {
			setupLog.Error(err, "Invalid Steam Web API configuration")
			os.Exit(2)
		}
		if err := mgr.Add(&controller.BuildVersionChecker{
			Client:    mgr.GetClient(),
			Namespace: namespace,
			Steam:     checker,
			Interval:  versionCheckInterval,
			Log:       ctrl.Log.WithName("version-check"),
		}); err != nil {
			setupLog.Error(err, "Failed to add the Steam version check")
			os.Exit(1)
		}
		setupLog.Info("Steam version check enabled", "interval", versionCheckInterval, "steamApiUrl", steamURL)
	} else {
		setupLog.Info("Steam version check disabled (--steam-version-check-interval=0)")
	}
	// +kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("Starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "Failed to run manager")
		os.Exit(1)
	}
}

const (
	roleController     = "controller"
	roleVersionWatcher = "version-watcher"
	// leaderElectionID is the name of the controller's leader election Lease (ui.DefaultLeaderLease).
	leaderElectionID = ui.DefaultLeaderLease
	// podNamespaceEnv is the pod's own namespace (Downward API), the default of --release-namespace.
	podNamespaceEnv = "POD_NAMESPACE"
	// steamKeyEnv holds the Steam Web API key if --steam-api-key-file is not set.
	steamKeyEnv = "STEAM_API_KEY"
)

// setNamespaces points the controller's manager at its two namespaces (spec §3, §5): the cache
// covers only the game namespace, where every managed object lives; the leader election Lease is
// Spawnpoint's own and lives in the release namespace. The controller reads nothing else from the
// release namespace (Steam key and webhook secret come in as env and file).
func setNamespaces(o *ctrl.Options, game, release string) {
	o.Cache.DefaultNamespaces = map[string]cache.Config{game: {}}
	o.LeaderElectionNamespace = release
}

// loadSteamKey reads the Steam Web API key from file, or from $STEAM_API_KEY without a file. The
// key is never logged.
func loadSteamKey(file string) (string, error) {
	if file == "" {
		return strings.TrimSpace(os.Getenv(steamKeyEnv)), nil
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	key := strings.TrimSpace(string(b))
	if key == "" {
		return "", fmt.Errorf("%s is empty", file)
	}
	return key, nil
}

// runTokenClaim claims the pod's GSLT (spec §9) and returns the process exit code. It retries
// until it gets a token or the container is stopped; the token is never logged.
func runTokenClaim(o tokenclaim.Options) int {
	log := ctrl.Log.WithName("token-claim")
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer cancel()
	if err := tokenclaim.Run(ctrl.LoggerInto(ctx, log), o); err != nil {
		log.Error(err, "Token claim stopped")
		return 1
	}
	return 0
}

// runVersionWatcher runs one version check (spec §6.4) and returns the process exit code.
func runVersionWatcher(o versionwatch.Options) int {
	log := ctrl.Log.WithName("version-watcher")
	c, err := client.New(ctrl.GetConfigOrDie(), client.Options{Scheme: scheme})
	if err != nil {
		log.Error(err, "Failed to create client")
		return 1
	}
	ctx, cancel := context.WithTimeout(ctrl.LoggerInto(context.Background(), log), time.Minute)
	defer cancel()
	if err := versionwatch.Run(ctx, c, o); err != nil {
		log.Error(err, "Version check failed")
		return 1
	}
	return 0
}

// runBuildVerifier runs the RCON check of the build test pod (spec §6.3) and returns the process
// exit code. The result goes to the termination message, where the build controller reads it.
func runBuildVerifier(o verifier.Options, terminationLog string) int {
	log := ctrl.Log.WithName("build-verifier")
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer cancel()
	res := verifier.Run(ctrl.LoggerInto(ctx, log), o)
	if err := verifier.WriteResult(terminationLog, res); err != nil {
		log.Error(err, "Failed to write the result")
		return 1
	}
	if res.Error != "" {
		log.Info("Verification failed", "error", res.Error)
		return 1
	}
	return 0
}

// runFakeCS2 runs the fake game server until it is stopped.
func runFakeCS2(o verifier.FakeServerOptions) int {
	log := ctrl.Log.WithName("fake-cs2")
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer cancel()
	if err := verifier.RunFakeServer(ctrl.LoggerInto(ctx, log), o); err != nil {
		log.Error(err, "Fake game server failed")
		return 1
	}
	return 0
}

// runRCONInit writes the RCON password of a game server pod (spec §9) and returns the process exit
// code. The password itself is never logged.
func runRCONInit(path string) int {
	log := ctrl.Log.WithName("rcon-init")
	created, err := sidecar.WritePassword(path)
	if err != nil {
		log.Error(err, "Failed to write the RCON password", "file", path)
		return 1
	}
	if created {
		log.Info("Wrote a new RCON password", "file", path)
	} else {
		log.Info("Kept the existing RCON password", "file", path)
	}
	return 0
}

// runSidecar connects to the Agones SDK server of the pod and runs the sidecar (spec §9) until the
// pod stops. It returns the process exit code.
func runSidecar(o sidecar.Options, store sidecar.PasswordStore) int {
	log := ctrl.Log.WithName("sidecar")
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer cancel()
	var sdk *agonessdk.SDK
	for attempt := 1; ; attempt++ {
		// NewSDK blocks up to 30s until the SDK server answers.
		s, err := agonessdk.NewSDK()
		if err == nil {
			sdk = s
			break
		}
		log.Info("Agones SDK not reachable yet", "attempt", attempt, "error", err.Error())
		select {
		case <-ctx.Done():
			return 0
		case <-time.After(2 * time.Second):
		}
	}
	if err := sidecar.Run(ctrl.LoggerInto(ctx, log), sdk, store, o); err != nil {
		log.Error(err, "Sidecar stopped, health pings end")
		return 1
	}
	return 0
}
