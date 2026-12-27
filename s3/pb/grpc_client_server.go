package pb

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"hanzo.ai/s3/s3/glog"
	"hanzo.ai/s3/s3/pb/volume_server_pb"
	"hanzo.ai/s3/s3/svc/mq"
	"hanzo.ai/s3/s3/util"

	"hanzo.ai/s3/s3/pb/filer_pb"
	"hanzo.ai/s3/s3/pb/master_pb"
	"hanzo.ai/s3/s3/pb/mq_pb"
	"hanzo.ai/s3/s3/svc/master"
	"hanzo.ai/s3/s3/svc/volume"

	"zap-proto.io/go/transport"
)

var (
	// localGrpcSockets maps gRPC port numbers to Unix socket paths for
	// services running in this process. Used by both the server side
	// (to start serving on the socket) and the client side (to dial it
	// instead of TCP for same-host RPCs).
	localGrpcSockets = make(map[int]string)
	// localGrpcHosts maps gRPC port → set of host strings that count as
	// "this machine" for that port. Only dials whose target host is in this
	// set are routed through the Unix socket; dials to other hosts that
	// happen to use the same port number go over TCP as normal.
	//
	// Without this host check the hijack was keyed purely on port, so a
	// remote server reusing one of our local gRPC ports (e.g. a standalone
	// `s3 volume -port=7334` defaulting `port.grpc=17334` against a
	// `s3 server` whose in-process volume socket is also on 17334) had
	// its inbound RPCs silently rerouted to our local Unix socket — see
	// issue #9254.
	localGrpcHosts       = make(map[int]map[string]struct{})
	localGrpcSocketsLock sync.RWMutex
)

func init() {
	t := http.DefaultTransport.(*http.Transport)
	t.MaxIdleConnsPerHost = 1024
	t.MaxIdleConns = 1024
	// Bind outbound HTTP to the -ip.bind source address. Reads the setting
	// per dial, so it applies regardless of when SetOutboundLocalIP runs
	// relative to this init.
	t.DialContext = util.OutboundDialContext
}

// RegisterLocalGrpcSocket registers a Unix socket path for a service running on
// host:grpcPort in this process. After this is called, any same-host dial to
// host:grpcPort (or to a loopback alias of host on the same port) is routed
// through the Unix socket. Dials to any other host on the same port still go
// over TCP.
//
// No-op on Windows: the /tmp/...sock paths callers pass are POSIX-only and
// the listen/dial would fail at runtime (#9430). Skipping registration leaves
// the maps empty, so resolveLocalGrpcSocket short-circuits and same-host RPCs
// go over TCP.
func RegisterLocalGrpcSocket(host string, grpcPort int, socketPath string) {
	if runtime.GOOS == "windows" {
		return
	}
	localGrpcSocketsLock.Lock()
	defer localGrpcSocketsLock.Unlock()
	localGrpcSockets[grpcPort] = socketPath
	hosts, ok := localGrpcHosts[grpcPort]
	if !ok {
		hosts = make(map[string]struct{})
		localGrpcHosts[grpcPort] = hosts
	}
	// The advertised host plus the well-known loopback aliases all refer
	// to "this machine"; the empty entry covers SplitHostPort outputs like
	// ":17334".
	for _, h := range []string{host, "", "localhost", "127.0.0.1", "::1"} {
		hosts[h] = struct{}{}
	}
}

// GetLocalGrpcSocket returns the Unix socket path for a gRPC port, or empty if not registered.
func GetLocalGrpcSocket(grpcPort int) string {
	localGrpcSocketsLock.RLock()
	defer localGrpcSocketsLock.RUnlock()
	return localGrpcSockets[grpcPort]
}

// resolveLocalGrpcSocket returns the Unix socket path to use for an outgoing
// dial, or empty if the dial should go over TCP. It matches both the host and
// the port: a remote peer that happens to reuse a local service's grpc port
// must not be rerouted to the local socket (issue #9254).
func resolveLocalGrpcSocket(address string) string {
	host, portStr, err := net.SplitHostPort(address)
	if err != nil {
		return ""
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return ""
	}
	localGrpcSocketsLock.RLock()
	defer localGrpcSocketsLock.RUnlock()
	if _, ok := localGrpcHosts[port][host]; !ok {
		return ""
	}
	return localGrpcSockets[port]
}

func hostAndPort(address string) (host string, port uint64, err error) {
	colonIndex := strings.LastIndex(address, ":")
	if colonIndex < 0 {
		return "", 0, fmt.Errorf("server should have hostname:port format: %v", address)
	}
	dotIndex := strings.LastIndex(address, ".")
	if dotIndex > colonIndex {
		// port format is "port.grpcPort"
		port, err = strconv.ParseUint(address[colonIndex+1:dotIndex], 10, 64)
		if err != nil {
			return "", 0, fmt.Errorf("server port parse error: %w", err)
		}
		return address[:colonIndex], port, err
	}
	port, err = strconv.ParseUint(address[colonIndex+1:], 10, 64)
	if err != nil {
		return "", 0, fmt.Errorf("server port parse error: %w", err)
	}

	return address[:colonIndex], port, err
}

func ServerToGrpcAddress(server string) (serverGrpcAddress string) {

	colonIndex := strings.LastIndex(server, ":")
	if colonIndex >= 0 {
		if dotIndex := strings.LastIndex(server, "."); dotIndex > colonIndex {
			// port format is "port.grpcPort"
			// return the host:grpcPort
			host := server[:colonIndex]
			grpcPort := server[dotIndex+1:]
			if _, err := strconv.ParseUint(grpcPort, 10, 64); err == nil {
				return util.JoinHostPort(host, int(0+util.ParseInt(grpcPort, 0)))
			}
		}
	}

	host, port, parseErr := hostAndPort(server)
	if parseErr != nil {
		glog.Fatalf("server address %s parse error: %v", server, parseErr)
	}

	grpcPort := int(port) + 10000

	return util.JoinHostPort(host, grpcPort)
}

func GrpcAddressToServerAddress(grpcAddress string) (serverAddress string) {
	host, grpcPort, parseErr := hostAndPort(grpcAddress)
	if parseErr != nil {
		glog.Fatalf("server grpc address %s parse error: %v", grpcAddress, parseErr)
	}

	port := int(grpcPort) - 10000

	return util.JoinHostPort(host, port)
}

// DialMasterZapAddr opens a ZAP connection to a master's native ZAP transport
// (the grpcPort+10000 offset, ToMasterZapAddress). Used by masterPool and by the
// volume-server heartbeat, which owns a dedicated long-lived conn rather than a
// pooled one. When grpc.master.cert/.key is
// configured it is PQ-secured TLS (transport.PQTLSConfig pins X25519MLKEM768, the
// PQ X-Wing curve) presenting the client cert and trusting grpc.ca — the same mTLS
// the legacy gRPC master client used. Otherwise plaintext (loopback / dev). The
// returned *Conn drives both unary Call and OpenStream.
func DialMasterZapAddr(addr string) (transport.Conn, error) {
	return DialZap(addr, "grpc.master")
}

const (
	poolKindFiler  uint8 = 1
	poolKindMaster uint8 = 2
	poolKindVolume uint8 = 3
	poolKindBroker uint8 = 4
)

type zapPoolKey struct {
	kind uint8
	addr string
}

// pooledZapConn holds a Pure-PQ verified transport.Conn (verified once at dial
// time by dialZapPurePQ) together with lazily cached, concurrency-safe typed
// service clients so hot-path RPCs avoid per-call X.509 certificate re-parsing
// and wrapper allocations.
type pooledZapConn struct {
	conn transport.Conn

	filerOnce  sync.Once
	filerCli   filer_pb.HanzoFilerClient
	masterOnce sync.Once
	masterCli  master_pb.HanzoClient
	volumeOnce sync.Once
	volumeCli  volume_server_pb.VolumeServerClient
	brokerOnce sync.Once
	brokerCli  mq_pb.HanzoMessagingClient
}

func (e *pooledZapConn) filer() filer_pb.HanzoFilerClient {
	e.filerOnce.Do(func() { e.filerCli = NewZapFilerClient(e.conn) })
	return e.filerCli
}

func (e *pooledZapConn) master() master_pb.HanzoClient {
	e.masterOnce.Do(func() { e.masterCli = master.New(e.conn, nil) })
	return e.masterCli
}

func (e *pooledZapConn) volume() volume_server_pb.VolumeServerClient {
	e.volumeOnce.Do(func() { e.volumeCli = volume.New(e.conn, nil) })
	return e.volumeCli
}

func (e *pooledZapConn) broker() mq_pb.HanzoMessagingClient {
	e.brokerOnce.Do(func() { e.brokerCli = mq.New(e.conn, nil) })
	return e.brokerCli
}

// zapConnPool is an RWMutex-sharded connection pool for Pure-PQ ZAP endpoints.
// Every dial function passed to it goes through DialZap / DialZapWithTLS, which
// enforces VerifyZapConnPQ fail-closed before a connection is cached.
type zapConnPool struct {
	dial  func(addr string) (transport.Conn, error)
	mu    sync.RWMutex
	conns map[zapPoolKey]*pooledZapConn
}

func newZapConnPool(dial func(addr string) (transport.Conn, error)) *zapConnPool {
	return &zapConnPool{dial: dial, conns: make(map[zapPoolKey]*pooledZapConn)}
}

func (p *zapConnPool) get(key zapPoolKey, resolveAddr func() string) (*pooledZapConn, error) {
	p.mu.RLock()
	e := p.conns[key]
	if e != nil && !e.conn.IsClosed() {
		p.mu.RUnlock()
		return e, nil
	}
	p.mu.RUnlock()

	nc, err := p.dial(resolveAddr())
	if err != nil {
		return nil, err
	}

	p.mu.Lock()
	if existing := p.conns[key]; existing != nil && !existing.conn.IsClosed() {
		p.mu.Unlock()
		_ = nc.Close()
		return existing, nil
	}
	entry := &pooledZapConn{conn: nc}
	p.conns[key] = entry
	p.mu.Unlock()
	return entry, nil
}

func (p *zapConnPool) evict(key zapPoolKey, entry *pooledZapConn) {
	p.mu.Lock()
	if p.conns[key] == entry {
		delete(p.conns, key)
	}
	p.mu.Unlock()
}

func (p *zapConnPool) closeAll() {
	p.mu.Lock()
	for k, e := range p.conns {
		_ = e.conn.Close()
		delete(p.conns, k)
	}
	p.mu.Unlock()
}

// masterPool reuses one Pure-PQ ZAP connection per master address across calls.
var masterPool = newZapConnPool(DialMasterZapAddr)

const maxDialOptionTLSPools = 64

var (
	dialOptionPoolsMu    sync.RWMutex
	dialOptionPools      = make(map[*tls.Config]*zapConnPool)
	dialOptionPoolsOrder []*tls.Config
)

// poolForDialOption returns a connection pool backed by opt.TLS when an
// explicit per-caller Pure-PQ *tls.Config is supplied (e.g. cross-cluster
// filer.sync -a.security/-b.security), or defaultPool when opt.TLS is nil.
// Pools are bounded to maxDialOptionTLSPools entries to prevent unbounded
// growth if callers construct transient *tls.Config instances.
func poolForDialOption(defaultPool *zapConnPool, opt DialOption) *zapConnPool {
	if opt.TLS == nil {
		return defaultPool
	}
	dialOptionPoolsMu.RLock()
	if p, ok := dialOptionPools[opt.TLS]; ok {
		dialOptionPoolsMu.RUnlock()
		return p
	}
	dialOptionPoolsMu.RUnlock()

	dialOptionPoolsMu.Lock()
	defer dialOptionPoolsMu.Unlock()
	if p, ok := dialOptionPools[opt.TLS]; ok {
		return p
	}
	if len(dialOptionPoolsOrder) >= maxDialOptionTLSPools {
		oldest := dialOptionPoolsOrder[0]
		dialOptionPoolsOrder = dialOptionPoolsOrder[1:]
		if oldPool, ok := dialOptionPools[oldest]; ok {
			delete(dialOptionPools, oldest)
			oldPool.closeAll()
		}
	}
	tlsCfg := opt.TLS
	p := newZapConnPool(func(addr string) (transport.Conn, error) {
		return DialZapWithTLS(addr, tlsCfg)
	})
	dialOptionPools[tlsCfg] = p
	dialOptionPoolsOrder = append(dialOptionPoolsOrder, tlsCfg)
	return p
}

// WithMasterClient runs fn with a master_pb.HanzoClient backed by a pooled ZAP
// connection to master's native transport. Honors grpcDialOption.TLS when set.
func WithMasterClient(ctx context.Context, streamingMode bool, masterAddr ServerAddress, grpcDialOption DialOption, waitForReady bool, fn func(client master_pb.HanzoClient) error) error {
	_, _ = ctx, waitForReady
	if !streamingMode {
		if local := resolveLocalMasterClient(masterAddr); local != nil {
			return fn(local)
		}
	}
	pool := poolForDialOption(masterPool, grpcDialOption)
	key := zapPoolKey{kind: poolKindMaster, addr: string(masterAddr)}
	entry, err := pool.get(key, masterAddr.ToMasterZapAddress)
	if err != nil {
		return err
	}
	err = fn(entry.master())
	if entry.conn.IsClosed() {
		pool.evict(key, entry)
	}
	return err
}

// dialVolumeZapAddr opens a ZAP connection to a volume-server grpc address.
func dialVolumeZapAddr(addr string) (transport.Conn, error) {
	return DialZap(addr, "grpc.volume")
}

// volumePool reuses one Pure-PQ ZAP connection per volume-server address.
var volumePool = newZapConnPool(dialVolumeZapAddr)

// WithVolumeServerClient dials the volume server over the native ZAP transport and
// runs fn with a volume_server_pb.VolumeServerClient backed by that connection
// (volume.New). Honors grpcDialOption.TLS when set.
func WithVolumeServerClient(streamingMode bool, volumeServer ServerAddress, grpcDialOption DialOption, fn func(client volume_server_pb.VolumeServerClient) error) error {
	_ = streamingMode
	pool := poolForDialOption(volumePool, grpcDialOption)
	key := zapPoolKey{kind: poolKindVolume, addr: string(volumeServer)}
	entry, err := pool.get(key, volumeServer.ToGrpcAddress)
	if err != nil {
		return err
	}
	err = fn(entry.volume())
	if entry.conn.IsClosed() {
		pool.evict(key, entry)
	}
	return err
}

// WithOneOfGrpcMasterClients tries each master address in turn over the ZAP
// transport, returning on the first that runs fn without error.
func WithOneOfGrpcMasterClients(streamingMode bool, masterGrpcAddresses map[string]ServerAddress, grpcDialOption DialOption, fn func(client master_pb.HanzoClient) error) (err error) {
	pool := poolForDialOption(masterPool, grpcDialOption)
	for _, masterAddress := range masterGrpcAddresses {
		if !streamingMode {
			if local := resolveLocalMasterClient(masterAddress); local != nil {
				err = fn(local)
				if err == nil {
					return nil
				}
				continue
			}
		}
		key := zapPoolKey{kind: poolKindMaster, addr: string(masterAddress)}
		entry, gerr := pool.get(key, masterAddress.ToMasterZapAddress)
		if gerr != nil {
			err = gerr
			continue
		}
		err = fn(entry.master())
		if entry.conn.IsClosed() {
			pool.evict(key, entry)
		}
		if err == nil {
			return nil
		}
	}

	return err
}

// DialBrokerZapAddr opens a ZAP connection to a broker address.
func DialBrokerZapAddr(addr string) (transport.Conn, error) {
	return DialZap(addr, "grpc.msg_broker")
}

// brokerPool reuses one Pure-PQ ZAP connection per broker address.
var brokerPool = newZapConnPool(DialBrokerZapAddr)

// WithBrokerGrpcClient dials the broker over the native ZAP transport and runs fn
// with a mq_pb.HanzoMessagingClient backed by that connection (mq.New).
// Honors grpcDialOption.TLS when set. The pooled connection outlives fn.
func WithBrokerGrpcClient(streamingMode bool, brokerGrpcAddress string, grpcDialOption DialOption, fn func(client mq_pb.HanzoMessagingClient) error) error {
	_ = streamingMode
	pool := poolForDialOption(brokerPool, grpcDialOption)
	key := zapPoolKey{kind: poolKindBroker, addr: brokerGrpcAddress}
	entry, err := pool.get(key, func() string { return brokerGrpcAddress })
	if err != nil {
		return err
	}
	err = fn(entry.broker())
	if entry.conn.IsClosed() {
		pool.evict(key, entry)
	}
	return err
}

func WithFilerClient(streamingMode bool, signature int32, filer ServerAddress, grpcDialOption DialOption, fn func(client filer_pb.HanzoFilerClient) error) error {

	return WithGrpcFilerClient(streamingMode, signature, filer, grpcDialOption, fn)

}

// dialFilerZapAddr opens a ZAP connection to a filer grpc address.
func dialFilerZapAddr(addr string) (transport.Conn, error) {
	return DialZap(addr, "grpc.filer")
}

// filerPool reuses one Pure-PQ ZAP connection per filer address across calls.
var filerPool = newZapConnPool(dialFilerZapAddr)

// WithGrpcFilerClient dials the filer over the native ZAP transport and runs fn
// with a filer_pb.HanzoFilerClient backed by that connection (NewZapFilerClient).
// Honors grpcDialOption.TLS when set (e.g. per-cluster security.toml in filer.sync).
func WithGrpcFilerClient(streamingMode bool, signature int32, filerAddress ServerAddress, grpcDialOption DialOption, fn func(client filer_pb.HanzoFilerClient) error) error {
	_ = signature
	if !streamingMode {
		if local := resolveLocalFilerClient(filerAddress); local != nil {
			return fn(local)
		}
	}
	pool := poolForDialOption(filerPool, grpcDialOption)
	key := zapPoolKey{kind: poolKindFiler, addr: string(filerAddress)}
	entry, err := pool.get(key, filerAddress.ToFilerZapAddress)
	if err != nil {
		return err
	}
	err = fn(entry.filer())
	if entry.conn.IsClosed() {
		pool.evict(key, entry)
	}
	return err
}

// WithOneOfGrpcFilerClients tries each filer address in turn over the ZAP
// transport, returning on the first that runs fn without error.
func WithOneOfGrpcFilerClients(streamingMode bool, filerAddresses []ServerAddress, grpcDialOption DialOption, fn func(client filer_pb.HanzoFilerClient) error) (err error) {
	pool := poolForDialOption(filerPool, grpcDialOption)
	for _, filerAddress := range filerAddresses {
		if !streamingMode {
			if local := resolveLocalFilerClient(filerAddress); local != nil {
				err = fn(local)
				if err == nil {
					return nil
				}
				continue
			}
		}
		key := zapPoolKey{kind: poolKindFiler, addr: string(filerAddress)}
		entry, gerr := pool.get(key, filerAddress.ToFilerZapAddress)
		if gerr != nil {
			err = gerr
			continue
		}
		err = fn(entry.filer())
		if entry.conn.IsClosed() {
			pool.evict(key, entry)
		}
		if err == nil {
			return nil
		}
	}

	return err
}
