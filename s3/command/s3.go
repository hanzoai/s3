package command

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io/ioutil"
	"net"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/mux"

	"hanzo.ai/s3/s3/glog"
	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/pb/filer_pb"
	"hanzo.ai/s3/s3/s3api"
	"hanzo.ai/s3/s3/s3api/s3err"
	"hanzo.ai/s3/s3/security"
	stats_collect "hanzo.ai/s3/s3/stats"
	"hanzo.ai/s3/s3/svc/object"
	"hanzo.ai/s3/s3/util"
	"hanzo.ai/s3/s3/util/grace"
	"hanzo.ai/s3/s3/util/version"
	"hanzo.ai/s3/s3/wire/iamadapt"
	s3wire "hanzo.ai/s3/s3/wire/s3"
	s3_lifecyclewire "hanzo.ai/s3/s3/wire/s3_lifecycle"
	"hanzo.ai/s3/s3/zapserver"
	"zap-proto.io/go/transport"
)

var (
	s3StandaloneOptions S3Options
)

// S3Options holds CLI flags for the S3 gateway. Every field is a pointer, and the
// code below dereferences them through the s3opt receiver without a nil check —
// so a field this struct gains must be registered by all four commands that build
// one (s3.go standalone, server.go, filer.go, mini.go) or that command segfaults
// the moment it starts S3. TestS3OptionsRegisteredEverywhere enforces exactly
// that, reading the required set out of this file rather than from a list.
type S3Options struct {
	filer                     *string
	bindIp                    *string
	port                      *int
	portHttps                 *int
	portGrpc                  *int
	portIceberg               *int
	zapPort                   *int
	zapEdgePort               *int
	config                    *string
	iamConfig                 *string
	domainName                *string
	allowedOrigins            *string
	tlsPrivateKey             *string
	tlsCertificate            *string
	tlsCACertificate          *string
	tlsVerifyClientCert       *bool
	metricsHttpPort           *int
	metricsHttpIp             *string
	allowDeleteBucketNotEmpty *bool
	auditLogConfig            *string
	localFilerSocket          *string
	dataCenter                *string
	localSocket               *string
	idleTimeout               *int
	concurrentUploadLimitMB   *int
	concurrentFileUploadLimit *int
	enableIam                 *bool
	iamReadOnly               *bool
	debug                     *bool
	debugPort                 *int
	cipher                    *bool
	externalUrl               *string
	defaultFileMode           *string
	cacheSizeMB               *int64
	// shutdownCtx, when non-nil, tells startS3Server/startIcebergServer to
	// gracefully shut down their HTTP/gRPC servers once the ctx is cancelled.
	// Used by s3 mini to orchestrate an ordered shutdown; nil for standalone
	// s3 s3.
	shutdownCtx context.Context
}

func init() {
	cmdS3.Run = runS3 // break init cycle
	s3StandaloneOptions.filer = cmdS3.Flag.String("filer", "localhost:8888", "comma-separated filer server addresses for high availability")
	s3StandaloneOptions.bindIp = cmdS3.Flag.String("ip.bind", "", "ip address to bind to. If empty, default to 0.0.0.0.")
	s3StandaloneOptions.port = cmdS3.Flag.Int("port", 8333, "s3 server http listen port")
	s3StandaloneOptions.portHttps = cmdS3.Flag.Int("port.https", 0, "s3 server https listen port")
	s3StandaloneOptions.portGrpc = cmdS3.Flag.Int("port.zap", 0, "s3 server internal ZAP listen port")
	s3StandaloneOptions.portIceberg = cmdS3.Flag.Int("port.iceberg", 8181, "Iceberg REST Catalog server listen port (0 to disable)")
	s3StandaloneOptions.zapPort = cmdS3.Flag.Int("zap.port", 0, "native ZAP service-mesh listen port for in-cloud callers (0 disables; external S3 clients use the HTTPS S3 API)")
	s3StandaloneOptions.zapEdgePort = cmdS3.Flag.Int("zap-edge.port", 0, "Pure-PQ mTLS 1.3 native binary ZAP API listen port wrapping the S3 API router (0 auto-defaults to 18902 when HANZO_PQ_TLS_DIR certs exist; env: S3_ZAP_EDGE_PORT / S3_ZAP_API_PORT)")
	s3StandaloneOptions.domainName = cmdS3.Flag.String("domainName", "", "suffix of the host name in comma separated list, {bucket}.{domainName}")
	s3StandaloneOptions.allowedOrigins = cmdS3.Flag.String("allowedOrigins", "*", "comma separated list of allowed origins")
	s3StandaloneOptions.dataCenter = cmdS3.Flag.String("dataCenter", "", "prefer to read and write to volumes in this data center")
	s3StandaloneOptions.config = cmdS3.Flag.String("config", "", "path to the config file")
	s3StandaloneOptions.iamConfig = cmdS3.Flag.String("iam.config", "", "path to the advanced IAM config file")
	s3StandaloneOptions.auditLogConfig = cmdS3.Flag.String("auditLogConfig", "", "path to the audit log config file")
	s3StandaloneOptions.tlsPrivateKey = cmdS3.Flag.String("key.file", "", "path to the TLS private key file")
	s3StandaloneOptions.tlsCertificate = cmdS3.Flag.String("cert.file", "", "path to the TLS certificate file")
	s3StandaloneOptions.tlsCACertificate = cmdS3.Flag.String("cacert.file", "", "path to the TLS CA certificate file")
	s3StandaloneOptions.tlsVerifyClientCert = cmdS3.Flag.Bool("tlsVerifyClientCert", false, "whether to verify the client's certificate")
	s3StandaloneOptions.metricsHttpPort = cmdS3.Flag.Int("metricsPort", 0, "Prometheus metrics listen port")
	s3StandaloneOptions.metricsHttpIp = cmdS3.Flag.String("metricsIp", "", "metrics listen ip. If empty, default to same as -ip.bind option.")
	cmdS3.Flag.Bool("allowEmptyFolder", true, "deprecated, ignored. Empty folder cleanup is now automatic.")
	s3StandaloneOptions.allowDeleteBucketNotEmpty = cmdS3.Flag.Bool("allowDeleteBucketNotEmpty", true, "allow recursive deleting all entries along with bucket")
	s3StandaloneOptions.localFilerSocket = cmdS3.Flag.String("localFilerSocket", "", "local filer socket path")
	s3StandaloneOptions.localSocket = cmdS3.Flag.String("localSocket", "", "default to /tmp/hanzo-s3-<port>.sock")
	s3StandaloneOptions.idleTimeout = cmdS3.Flag.Int("idleTimeout", 120, "connection idle seconds")
	s3StandaloneOptions.concurrentUploadLimitMB = cmdS3.Flag.Int("concurrentUploadLimitMB", 0, "limit total concurrent upload size, 0 means unlimited")
	s3StandaloneOptions.concurrentFileUploadLimit = cmdS3.Flag.Int("concurrentFileUploadLimit", 0, "limit number of concurrent file uploads, 0 means unlimited")
	s3StandaloneOptions.enableIam = cmdS3.Flag.Bool("iam", true, "enable embedded IAM API on the same port")
	s3StandaloneOptions.iamReadOnly = cmdS3.Flag.Bool("iam.readOnly", true, "disable IAM write operations on this server")
	s3StandaloneOptions.debug = cmdS3.Flag.Bool("debug", false, "serves runtime profiling data via pprof on the port specified by -debug.port")
	s3StandaloneOptions.debugPort = cmdS3.Flag.Int("debug.port", 6060, "http port for debugging")
	s3StandaloneOptions.cipher = cmdS3.Flag.Bool("encryptVolumeData", false, "encrypt data on volume servers")
	s3StandaloneOptions.externalUrl = cmdS3.Flag.String("externalUrl", "", "the external URL clients use to connect (e.g. https://api.example.com:9000). Used for S3 signature verification behind a reverse proxy. Falls back to S3_EXTERNAL_URL env var.")
	s3StandaloneOptions.defaultFileMode = cmdS3.Flag.String("defaultFileMode", "", "default file mode for S3 uploaded objects, e.g. 0660, 0644, 0666")
	s3StandaloneOptions.cacheSizeMB = cmdS3.Flag.Int64("cacheCapacityMB", 0, "in-memory chunk cache capacity in MB for S3 GETs shared across requests (0 disables)")
}

var cmdS3 = &Command{
	UsageLine: "s3 [-port=8333] [-filer=<ip:port>[,<ip:port>]...] [-config=</path/to/config.json>]",
	Short:     "start a s3 API compatible server that is backed by filer(s)",
	Long: `start a s3 API compatible server that is backed by filer(s).

	Multiple filer addresses can be specified for high availability, separated by commas.
	The S3 server will automatically failover between filers if one becomes unavailable.

	By default, you can use any access key and secret key to access the S3 APIs.
	To enable credential based access, create a config.json file similar to this:

{
  "identities": [
    {
      "name": "anonymous",
      "actions": [
        "Read"
      ]
    },
    {
      "name": "some_admin_user",
      "credentials": [
        {
          "accessKey": "some_access_key1",
          "secretKey": "some_secret_key1"
        }
      ],
      "actions": [
        "Admin",
        "Read",
        "List",
        "Tagging",
        "Write"
      ]
    },
    {
      "name": "some_read_only_user",
      "credentials": [
        {
          "accessKey": "some_access_key2",
          "secretKey": "some_secret_key2"
        }
      ],
      "actions": [
        "Read"
      ]
    },
    {
      "name": "some_normal_user",
      "credentials": [
        {
          "accessKey": "some_access_key3",
          "secretKey": "some_secret_key3"
        }
      ],
      "actions": [
        "Read",
        "List",
        "Tagging",
        "Write"
      ]
    },
    {
      "name": "user_limited_to_bucket1",
      "credentials": [
        {
          "accessKey": "some_access_key4",
          "secretKey": "some_secret_key4"
        }
      ],
      "actions": [
        "Read:bucket1",
        "List:bucket1",
        "Tagging:bucket1",
        "Write:bucket1"
      ]
    }
  ]
}

	Alternatively, you can use environment variables as fallback admin credentials:

	AWS_ACCESS_KEY_ID=your_access_key AWS_SECRET_ACCESS_KEY=your_secret_key s3 s3

	Environment variables are only used when no S3 configuration file is provided
	and no configuration is available from the filer. This provides a simple way
	to get started without requiring configuration files.

`,
}

func runS3(cmd *Command, args []string) bool {
	if *s3StandaloneOptions.debug {
		grace.StartDebugServer(*s3StandaloneOptions.debugPort)
	}

	s3StandaloneOptions.resolvePaths()
	util.LoadSecurityConfiguration()

	switch {
	case *s3StandaloneOptions.metricsHttpIp != "":
		// noting to do, use s3StandaloneOptions.metricsHttpIp
	case *s3StandaloneOptions.bindIp != "":
		*s3StandaloneOptions.metricsHttpIp = *s3StandaloneOptions.bindIp
	}
	go stats_collect.StartMetricsServer(*s3StandaloneOptions.metricsHttpIp, *s3StandaloneOptions.metricsHttpPort)

	return s3StandaloneOptions.startS3Server()

}

// resolveExternalUrl returns the external URL from the flag or falls back to the S3_EXTERNAL_URL env var.
func (s3opt *S3Options) resolveExternalUrl() string {
	if s3opt.externalUrl != nil && *s3opt.externalUrl != "" {
		return *s3opt.externalUrl
	}
	return os.Getenv("S3_EXTERNAL_URL")
}

func (s3opt *S3Options) parseDefaultFileMode() (uint32, error) {
	if s3opt.defaultFileMode == nil || *s3opt.defaultFileMode == "" {
		return 0, nil
	}
	mode, err := strconv.ParseUint(*s3opt.defaultFileMode, 8, 32)
	if err != nil {
		return 0, fmt.Errorf("invalid defaultFileMode %q: %v", *s3opt.defaultFileMode, err)
	}
	return uint32(mode), nil
}

// resolvePaths expands "~" in every user-supplied path flag so callers
// that share these pointers (e.g. server.go propagating s3Options.config
// to filerOptions.s3ConfigFile before startS3Server runs) see resolved
// values. Idempotent — safe to call from any entry point.
func (s3opt *S3Options) resolvePaths() {
	*s3opt.config = util.ResolvePath(*s3opt.config)
	*s3opt.iamConfig = util.ResolvePath(*s3opt.iamConfig)
	*s3opt.tlsCertificate = util.ResolvePath(*s3opt.tlsCertificate)
	*s3opt.tlsPrivateKey = util.ResolvePath(*s3opt.tlsPrivateKey)
	*s3opt.tlsCACertificate = util.ResolvePath(*s3opt.tlsCACertificate)
	*s3opt.auditLogConfig = util.ResolvePath(*s3opt.auditLogConfig)
}

func (s3opt *S3Options) startS3Server() bool {

	transportPolicy, policyErr := resolveS3TransportPolicy(s3opt)
	if policyErr != nil {
		glog.Fatalf("S3 API Server startup refused: %v", policyErr)
	}

	// Before the first filer dial below; gRPC caches conns and binds at dial time.
	util.SetOutboundLocalIP(*s3opt.bindIp)

	filerAddresses := pb.ServerAddresses(*s3opt.filer).ToAddresses()

	filerBucketsPath := "/buckets"
	filerGroup := ""
	var masterAddresses []pb.ServerAddress

	grpcDialOption := security.LoadClientTLS(util.GetViper(), "grpc.client")

	// metrics read from the filer
	var metricsAddress string
	var metricsIntervalSec int

	for {
		err := pb.WithOneOfGrpcFilerClients(false, filerAddresses, grpcDialOption, func(client filer_pb.HanzoFilerClient) error {
			// Bound each attempt so this required-config read cannot block forever
			// when a filer accepts TCP (kube endpoints on a cold/co-restart) but is
			// not yet answering RPCs. On deadline the enclosing for-loop sleeps and
			// retries — the intended behavior, which an unbounded ctx defeats.
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			resp, err := client.GetFilerConfiguration(ctx, &filer_pb.GetFilerConfigurationRequest{})
			if err != nil {
				return fmt.Errorf("get filer configuration: %v", err)
			}
			filerBucketsPath = resp.DirBuckets
			filerGroup = resp.FilerGroup
			// Get master addresses for filer discovery
			masterAddresses = pb.ServerAddresses(strings.Join(resp.Masters, ",")).ToAddresses()
			metricsAddress, metricsIntervalSec = resp.MetricsAddress, int(resp.MetricsIntervalSec)
			glog.V(0).Infof("S3 read filer buckets dir: %s", filerBucketsPath)
			if len(masterAddresses) > 0 {
				glog.V(0).Infof("S3 read master addresses for discovery: %v", masterAddresses)
			}
			return nil
		})
		if err != nil {
			glog.V(2).Infof("wait to connect to filers %v grpc address", filerAddresses)
			time.Sleep(time.Second)
		} else {
			glog.V(0).Infof("connected to filers %v", filerAddresses)
			break
		}
	}

	go stats_collect.LoopPushingMetric("s3", stats_collect.SourceName(uint32(*s3opt.port)), metricsAddress, metricsIntervalSec)

	router := mux.NewRouter().SkipClean(true)
	var localFilerSocket string
	if s3opt.localFilerSocket != nil {
		localFilerSocket = *s3opt.localFilerSocket
	}
	var s3ApiServer *s3api.S3ApiServer
	var s3ApiServer_err error

	// Create S3 server with optional advanced IAM integration
	var iamConfigPath string
	if s3opt.iamConfig != nil && *s3opt.iamConfig != "" {
		iamConfigPath = *s3opt.iamConfig
		glog.V(0).Infof("Starting S3 API Server with advanced IAM integration")
	} else {
		glog.V(0).Infof("Starting S3 API Server with standard IAM")
	}

	if *s3opt.portGrpc == 0 {
		*s3opt.portGrpc = 10000 + *s3opt.port
	}
	if *s3opt.bindIp == "" {
		*s3opt.bindIp = "0.0.0.0"
	}

	defaultFileMode, fileModeErr := s3opt.parseDefaultFileMode()
	if fileModeErr != nil {
		glog.Fatalf("S3 API Server startup error: %v", fileModeErr)
	}

	s3ApiServer, s3ApiServer_err = s3api.NewS3ApiServer(router, &s3api.S3ApiServerOption{
		Filers:                    filerAddresses,
		Masters:                   masterAddresses,
		Port:                      *s3opt.port,
		Config:                    *s3opt.config,
		DomainName:                *s3opt.domainName,
		AllowedOrigins:            strings.Split(*s3opt.allowedOrigins, ","),
		BucketsPath:               filerBucketsPath,
		GrpcDialOption:            grpcDialOption,
		AllowDeleteBucketNotEmpty: *s3opt.allowDeleteBucketNotEmpty,
		LocalFilerSocket:          localFilerSocket,
		DataCenter:                *s3opt.dataCenter,
		FilerGroup:                filerGroup,
		IamConfig:                 iamConfigPath, // Advanced IAM config (optional)
		ConcurrentUploadLimit:     int64(*s3opt.concurrentUploadLimitMB) * 1024 * 1024,
		ConcurrentFileUploadLimit: int64(*s3opt.concurrentFileUploadLimit),
		EnableIam:                 *s3opt.enableIam, // Embedded IAM API (enabled by default)
		IamReadOnly:               *s3opt.iamReadOnly,
		Cipher:                    *s3opt.cipher, // encrypt data on volume servers
		BindIp:                    *s3opt.bindIp,
		GrpcPort:                  *s3opt.portGrpc,
		ExternalUrl:               s3opt.resolveExternalUrl(),
		DefaultFileMode:           defaultFileMode,
		CacheSizeMB:               *s3opt.cacheSizeMB,
	})
	if s3ApiServer_err != nil {
		glog.Fatalf("S3 API Server startup error: %v", s3ApiServer_err)
	}
	defer s3ApiServer.Shutdown()

	// Native ZAP S3 object service (:18901) for the Hanzo mesh. Backed by the
	// same chunked volume storage, filerClient/readerCache, and S3/IAM
	// authorizer as the HTTP S3 gateway (:9000) for 100% parity.
	var zapObjSrv *transport.Server
	if *s3opt.zapPort > 0 {
		zapStore := object.NewFilerStoreWithOptions(object.FilerStoreOptions{
			Filers:                    filerAddresses,
			DialOption:                grpcDialOption,
			BucketsPath:               filerBucketsPath,
			DataCenter:                *s3opt.dataCenter,
			FilerGroup:                filerGroup,
			Cipher:                    *s3opt.cipher,
			DefaultFileMode:           defaultFileMode,
			AllowDeleteBucketNotEmpty: *s3opt.allowDeleteBucketNotEmpty,
			FilerClient:               s3ApiServer.FilerClient(),
			ReaderCache:               s3ApiServer.ReaderCache(),
			LockClient:                s3ApiServer.LockClient(),
		})
		zapAuth := s3ZAPAuthorizer{s3a: s3ApiServer}
		zapAddr := util.JoinHostPort(*s3opt.bindIp, *s3opt.zapPort)
		tlsCfg, tlsErr := pb.MustPQServerTLSConfig(util.GetViper(), "grpc.s3")
		if tlsErr != nil {
			glog.Fatalf("native ZAP S3 service on port %d refused (PQ-TLS required): %v", *s3opt.zapPort, tlsErr)
		}
		var err error
		zapObjSrv, err = object.ServePurePQ("tcp", zapAddr, zapStore, tlsCfg, object.WithAuthorizer(zapAuth))
		if err != nil {
			glog.Fatalf("native ZAP S3 Pure-PQ mTLS service on %s failed to start: %v", zapAddr, err)
		}
		glog.V(0).Infof("Native ZAP S3 service listening over Pure-PQ mTLS (MLKEM1024+ML-DSA) on %s", zapAddr)
		defer zapObjSrv.Close()
	}

	// Pure-PQ mTLS 1.3 native binary ZAP listener (MsgTypeOpRequest 0x82 -> MsgTypeOpResponse 0x83) wrapping the
	// exact same S3 HTTP API router (including /healthz, /readyz, /status, and
	// streaming large GET/PUT object bodies).
	var zapEdgeSrv *zapserver.Server
	if transportPolicy.ZapEdgePort > 0 {
		var err error
		if transportPolicy.DeprecatedEnvAlias != "" {
			glog.Warningf("S3 env %s is deprecated; use S3_ZAP_EDGE_PORT (or S3_ZAP_API_PORT) instead", transportPolicy.DeprecatedEnvAlias)
		}
		zapEdgeSrv, err = startS3ZapEdgeServer(*s3opt.bindIp, transportPolicy.ZapEdgePort, router)
		if err != nil {
			glog.Fatalf("S3 Pure-PQ native binary ZAP server on %s:%d failed to start: %v", *s3opt.bindIp, transportPolicy.ZapEdgePort, err)
		}
		defer zapEdgeSrv.Close()
		glog.V(0).Infof("Start Hanzo S3 API Server %s over Pure-PQ mTLS 1.3 native binary ZAP (MLKEM1024+ML-DSA-65) at %s",
			version.Version(), zapEdgeSrv.Addr().String())
	}

	if runtime.GOOS != "windows" && transportPolicy.StartPlaintextHTTP {
		localSocket := *s3opt.localSocket
		if localSocket == "" {
			localSocket = fmt.Sprintf("/tmp/hanzo-s3-%d.sock", *s3opt.port)
		}
		if err := os.Remove(localSocket); err != nil && !os.IsNotExist(err) {
			glog.Fatalf("Failed to remove %s, error: %s", localSocket, err.Error())
		}
		go func() {
			// start on local unix socket
			s3SocketListener, err := net.Listen("unix", localSocket)
			if err != nil {
				glog.Fatalf("Failed to listen on %s: %v", localSocket, err)
			}
			if err := newHttpServer(router, nil).Serve(s3SocketListener); err != nil && err != http.ErrServerClosed {
				glog.Fatalf("Failed to start S3 http server: %v", err)
			}
		}()
	}

	var s3ApiListener, s3ApiLocalListener net.Listener
	if transportPolicy.NeedMainPortListen {
		var err error
		listenAddress := fmt.Sprintf("%s:%d", *s3opt.bindIp, *s3opt.port)
		s3ApiListener, s3ApiLocalListener, err = util.NewIpAndLocalListeners(
			*s3opt.bindIp, *s3opt.port, time.Duration(*s3opt.idleTimeout)*time.Second)
		if err != nil {
			glog.Fatalf("S3 API Server listener on %s error: %v", listenAddress, err)
		}
	}

	if len(*s3opt.auditLogConfig) > 0 {
		s3err.InitAuditLog(*s3opt.auditLogConfig)
		if s3err.Logger != nil {
			defer s3err.Logger.Close()
		}
	}

	// HanzoS3LifecycleInternal speaks native Pure-PQ mTLS 1.3 ZAP on the same
	// port the gRPC server used to bind (the lifecycle worker / shell dial it
	// directly). The S3ApiServer is the live LifecycleDeleter backend; the
	// re-fetch + identity-CAS + object-lock business logic reads the zero-copy
	// wire request view directly — no protobuf, no bridge.
	grpcPort := *s3opt.portGrpc
	lifecycleAddr := util.JoinHostPort(*s3opt.bindIp, grpcPort)
	lifecycleDispatch := s3_lifecyclewire.Dispatch(s3ApiServer)
	lifecycleSrv, _, err := pb.ListenStreamZap(lifecycleAddr, "grpc.s3", lifecycleDispatch, nil)
	if err != nil {
		glog.Fatalf("s3 failed to serve Pure-PQ ZAP lifecycle listener on %s: %v", lifecycleAddr, err)
	}
	grace.OnInterrupt(func() { _ = lifecycleSrv.Close() })
	glog.V(0).Infof("HanzoS3LifecycleInternal Pure-PQ mTLS 1.3 ZAP service listening on %s", lifecycleAddr)
	if host := *s3opt.bindIp; host != "" && host != "0.0.0.0" && host != "127.0.0.1" && host != "localhost" && host != "[::]" && host != "[::1]" {
		localLifecycleAddr := util.JoinHostPort("localhost", grpcPort)
		if localLifecycleSrv, _, lErr := pb.ListenStreamZap(localLifecycleAddr, "grpc.s3", lifecycleDispatch, nil); lErr != nil {
			glog.V(0).Infof("skip starting lifecycle Pure-PQ ZAP on %s: %v", localLifecycleAddr, lErr)
		} else {
			grace.OnInterrupt(func() { _ = localLifecycleSrv.Close() })
		}
	}

	// HanzoS3IamCache runs on its own Pure-PQ mTLS 1.3 ZAP transport listener
	// (filer -> S3 cache propagation), no longer on the shared gRPC server. Its
	// port is derived from the gRPC port so the propagating filer can find it via
	// the cluster node list. Non-fatal: a cache-listener failure must never take
	// down S3.
	var iamCacheSrv *transport.Server
	iamCacheAddr := iamadapt.CacheZapAddress(util.JoinHostPort(*s3opt.bindIp, grpcPort))
	if srv, _, iamCacheErr := pb.ListenStreamZap(iamCacheAddr, "grpc.s3", func(env []byte) ([]byte, error) {
		return s3wire.DispatchHanzoS3IamCache(s3ApiServer, env)
	}, nil); iamCacheErr != nil {
		glog.Errorf("s3 IAM cache ZAP listener on %s failed to start (S3 unaffected): %v", iamCacheAddr, iamCacheErr)
	} else {
		iamCacheSrv = srv
		grace.OnInterrupt(func() { _ = iamCacheSrv.Close() })
		glog.V(0).Infof("HanzoS3IamCache Pure-PQ mTLS 1.3 ZAP service listening on %s", iamCacheAddr)
	}

	stopAuxiliaryServers := func() {
		if zapEdgeSrv != nil {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = zapEdgeSrv.Shutdown(shutdownCtx)
			cancel()
		}
		lifecycleSrv.Close()
		if iamCacheSrv != nil {
			iamCacheSrv.Close()
		}
		if zapObjSrv != nil {
			zapObjSrv.Close()
		}
	}

	var httpsS *http.Server
	if *s3opt.tlsPrivateKey != "" {
		// Check for port conflict when both HTTP and HTTPS are enabled on the same port
		if *s3opt.portHttps > 0 && *s3opt.portHttps == *s3opt.port {
			glog.Fatalf("S3 API Server error: -s3.port.https (%d) cannot be the same as -s3.port (%d)", *s3opt.portHttps, *s3opt.port)
		}

		getCert, certProvider, err := security.NewReloadingServerCertificate(*s3opt.tlsCertificate, *s3opt.tlsPrivateKey)
		if err != nil {
			glog.Fatalf("S3 API Server failed to load HTTPS certificate: %v", err)
		}
		grace.OnInterrupt(certProvider.Close)

		cryptoPolicy := zapserver.ResolveCryptoPolicy()
		caCertPool := x509.NewCertPool()
		if *s3opt.tlsCACertificate != "" {
			// load CA certificate file and validate against active crypto policy (P-256 strictly banned)
			caCertFile, err := ioutil.ReadFile(*s3opt.tlsCACertificate)
			if err != nil {
				glog.Fatalf("error reading CA certificate: %v", err)
			}
			caCertPool, err = zapserver.ParseCAPool(caCertFile, cryptoPolicy)
			if err != nil {
				glog.Fatalf("error validating S3 HTTPS CA certificate: %v", err)
			}
		}

		clientAuth := tls.NoClientCert
		if *s3opt.tlsVerifyClientCert {
			clientAuth = tls.RequireAndVerifyClientCert
		}

		tlsConfig := &tls.Config{
			GetCertificate: getCert,
			ClientAuth:     clientAuth,
			ClientCAs:      caCertPool,
		}
		err = security.FixTlsConfig(util.GetViper(), tlsConfig)
		if err != nil {
			glog.Fatalf("error with tls config: %v", err)
		}
		if err = zapserver.HardenHTTPSTLS(tlsConfig, cryptoPolicy); err != nil {
			glog.Fatalf("error hardening S3 HTTPS TLS config: %v", err)
		}
		if _, err = tlsConfig.GetCertificate(&tls.ClientHelloInfo{}); err != nil {
			glog.Fatalf("S3 API Server HTTPS certificate rejected by crypto policy: %v", err)
		}
		if *s3opt.portHttps == 0 {
			glog.V(0).Infof("Start Hanzo S3 API Server %s at https port %d", version.Version(), *s3opt.port)
			if s3ApiLocalListener != nil {
				go func() {
					if err = newHttpServer(router, tlsConfig).ServeTLS(s3ApiLocalListener, "", ""); err != nil {
						glog.Fatalf("S3 API Server Fail to serve: %v", err)
					}
				}()
			}
			httpS := newHttpServer(router, tlsConfig)
			if s3opt.shutdownCtx != nil {
				go func() {
					<-s3opt.shutdownCtx.Done()
					s3ApiServer.SetDraining()
					httpS.Shutdown(context.Background())
					stopAuxiliaryServers()
				}()
			} else {
				// Register last so LIFO grace.OnInterrupt runs SetDraining first on SIGTERM.
				grace.OnInterrupt(s3ApiServer.SetDraining)
			}
			if err = httpS.ServeTLS(s3ApiListener, "", ""); err != nil && err != http.ErrServerClosed {
				glog.Fatalf("S3 API Server Fail to serve: %v", err)
			}
			return true
		} else {
			glog.V(0).Infof("Start Hanzo S3 API Server %s at https port %d", version.Version(), *s3opt.portHttps)
			s3ApiListenerHttps, s3ApiLocalListenerHttps, err := util.NewIpAndLocalListeners(
				*s3opt.bindIp, *s3opt.portHttps, time.Duration(*s3opt.idleTimeout)*time.Second)
			if err != nil {
				glog.Fatalf("S3 API HTTPS listener on %s:%d error: %v", *s3opt.bindIp, *s3opt.portHttps, err)
			}
			if s3ApiLocalListenerHttps != nil {
				go func() {
					if err = newHttpServer(router, tlsConfig).ServeTLS(s3ApiLocalListenerHttps, "", ""); err != nil && err != http.ErrServerClosed {
						glog.Fatalf("S3 API Server Fail to serve: %v", err)
					}
				}()
			}
			httpsS = newHttpServer(router, tlsConfig)
			go func() {
				if err = httpsS.ServeTLS(s3ApiListenerHttps, "", ""); err != nil && err != http.ErrServerClosed {
					glog.Fatalf("S3 API Server Fail to serve: %v", err)
				}
			}()
		}
	}
	if transportPolicy.StartPlaintextHTTP {
		glog.V(0).Infof("Start Hanzo S3 API Server %s at http port %d", version.Version(), *s3opt.port)
		if s3ApiLocalListener != nil {
			go func() {
				if err = newHttpServer(router, nil).Serve(s3ApiLocalListener); err != nil {
					glog.Fatalf("S3 API Server Fail to serve: %v", err)
				}
			}()
		}
		httpS := newHttpServer(router, nil)
		if s3opt.shutdownCtx != nil {
			go func() {
				<-s3opt.shutdownCtx.Done()
				s3ApiServer.SetDraining()
				httpS.Shutdown(context.Background())
				if httpsS != nil {
					httpsS.Shutdown(context.Background())
				}
				stopAuxiliaryServers()
			}()
		} else {
			// Register last so LIFO grace.OnInterrupt runs SetDraining first on SIGTERM.
			grace.OnInterrupt(s3ApiServer.SetDraining)
		}
		if err = httpS.Serve(s3ApiListener); err != nil && err != http.ErrServerClosed {
			glog.Fatalf("S3 API Server Fail to serve: %v", err)
		}
	} else if transportPolicy.RequirePQ {
		glog.V(0).Infof("Strict Pure-PQ default active (HANZO_ZAP_REQUIRE_PQ!=false): plaintext S3 HTTP listener on port %d disabled (set S3_ALLOW_PLAINTEXT_HTTP=true or HANZO_ZAP_REQUIRE_PQ=false to opt in); S3 API is served exclusively over Pure-PQ native binary ZAP API (port %d) and native binary ZAP object service (port %d)",
			*s3opt.port, transportPolicy.ZapEdgePort, transportPolicy.ZapObjectPort)
		if s3opt.shutdownCtx != nil {
			<-s3opt.shutdownCtx.Done()
			s3ApiServer.SetDraining()
			if httpsS != nil {
				httpsS.Shutdown(context.Background())
			}
			stopAuxiliaryServers()
		} else {
			grace.OnInterrupt(func() {
				s3ApiServer.SetDraining()
				if httpsS != nil {
					httpsS.Shutdown(context.Background())
				}
				stopAuxiliaryServers()
			})
			select {}
		}
	}

	return true

}

// deriveS3AdvertisedEndpoint builds the S3 endpoint URL to advertise to
// Iceberg catalog clients as part of LoadTable FileIO config. To avoid
// hijacking correctly-configured clients (Spark/Trino/PyIceberg all bring
// their own s3.endpoint), advertising is strictly opt-in and returns ""
// whenever no reliable value is available:
//   - -s3.externalUrl / S3_EXTERNAL_URL wins and supports reverse-proxy
//     deployments.
//   - Otherwise the bind IP is used only when it is explicit and not a
//     wildcard (0.0.0.0 / ::), with the scheme picked from TLS config and
//     IPv6 literals bracketed via util.JoinHostPort.
//
// See issue #9103.
func (s3opt *S3Options) deriveS3AdvertisedEndpoint() string {
	if ext := strings.TrimRight(s3opt.resolveExternalUrl(), "/"); ext != "" {
		return ext
	}

	host := ""
	if s3opt.bindIp != nil {
		host = *s3opt.bindIp
	}
	switch host {
	case "", "0.0.0.0", "::", "[::]":
		return ""
	}

	scheme := "http"
	port := 0
	if s3opt.port != nil {
		port = *s3opt.port
	}
	if s3opt.tlsPrivateKey != nil && *s3opt.tlsPrivateKey != "" {
		scheme = "https"
		if s3opt.portHttps != nil && *s3opt.portHttps > 0 {
			port = *s3opt.portHttps
		}
	}
	return fmt.Sprintf("%s://%s", scheme, util.JoinHostPort(host, port))
}

// s3ZAPAuthorizer bridges S3ApiServer's IAM + bucket policy engine onto the
// native ZAP object service's Authorizer and BucketFilter contracts.
type s3ZAPAuthorizer struct {
	s3a *s3api.S3ApiServer
}

func (a s3ZAPAuthorizer) Authorize(ctx context.Context, creds object.Credentials, action, bucket, key string) error {
	return a.s3a.AuthorizeCredentials(ctx, creds.AccessKey, creds.SecretKey, creds.SessionToken, action, bucket, key)
}

func (a s3ZAPAuthorizer) CanListBucket(ctx context.Context, creds object.Credentials, bucket string) bool {
	return a.s3a.CanListBucketCredentials(ctx, creds.AccessKey, creds.SecretKey, creds.SessionToken, bucket)
}
