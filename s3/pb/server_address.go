package pb

import (
	"fmt"
	"net"
	"strconv"
	"strings"

	"hanzo.ai/s3/s3/pb/master_pb"
	"hanzo.ai/s3/s3/util"
)

type ServerAddress string
type ServerAddresses string
type ServerSrvAddress string

func NewServerAddress(host string, port int, grpcPort int) ServerAddress {
	if grpcPort == 0 {
		return ServerAddress(util.JoinHostPort(host, port))
	}
	return ServerAddress(util.JoinHostPort(host, port) + "." + strconv.Itoa(grpcPort))
}

func NewServerAddressWithGrpcPort(address string, grpcPort int) ServerAddress {
	if grpcPort == 0 {
		return ServerAddress(address)
	}
	return ServerAddress(address + "." + strconv.Itoa(grpcPort))
}

func NewServerAddressFromDataNode(dn *master_pb.DataNodeInfo) ServerAddress {
	// Use Address field if available (new behavior), fall back to Id for backward compatibility
	addr := dn.Address
	if addr == "" {
		addr = dn.Id // backward compatibility: old nodes use ip:port as id
	}
	return NewServerAddressWithGrpcPort(addr, int(dn.GrpcPort))
}

func NewServerAddressFromLocation(dn *master_pb.Location) ServerAddress {
	return NewServerAddressWithGrpcPort(dn.Url, int(dn.GrpcPort))
}

func (sa ServerAddress) String() string {
	return sa.ToHttpAddress()
}

func (sa ServerAddress) ToHttpAddress() string {
	portsSepIndex := strings.LastIndex(string(sa), ":")
	if portsSepIndex < 0 {
		return string(sa)
	}
	if portsSepIndex+1 >= len(sa) {
		return string(sa)
	}
	ports := string(sa[portsSepIndex+1:])
	sepIndex := strings.LastIndex(string(ports), ".")
	if sepIndex >= 0 {
		host := string(sa[0:portsSepIndex])
		return util.JoinHostPortStr(host, ports[0:sepIndex])
	}
	return string(sa)
}

func (sa ServerAddress) Equals(other ServerAddress) bool {
	if sa == other {
		return true
	}
	return sa.ToHttpAddress() == other.ToHttpAddress()
}

func (sa ServerAddress) ToGrpcAddress() string {
	portsSepIndex := strings.LastIndex(string(sa), ":")
	if portsSepIndex < 0 {
		return string(sa)
	}
	if portsSepIndex+1 >= len(sa) {
		return string(sa)
	}
	ports := string(sa[portsSepIndex+1:])
	sepIndex := strings.LastIndex(ports, ".")
	if sepIndex >= 0 {
		host := string(sa[0:portsSepIndex])
		return util.JoinHostPortStr(host, ports[sepIndex+1:])
	}
	return ServerToGrpcAddress(string(sa))
}

// ZapPortOffset is the deterministic offset that derives a service's native ZAP
// listener port from its gRPC port (grpcPort+10000, i.e. httpPort+20000). Used
// for both the IAM and master ZAP endpoints.
const ZapPortOffset = 10000

// ZapPort derives the ZAP listener port from a gRPC port, overflow-safe. The
// nominal offset is +ZapPortOffset, but a high grpcPort (e.g. an ephemeral test
// port near 55535) would push grpcPort+10000 past 65535. Folding the offset as a
// rotation of the valid port space [1,65535] keeps the result a legal port while
// staying bijective, so every caller — client (ToIamZapAddress/ToMasterZapAddress)
// and server (the master and IAM listeners) — derives the same port from the same
// grpcPort and they always agree. For the common case (grpcPort <= 55535) it is a
// plain grpcPort+10000.
func ZapPort(grpcPort int) int {
	const maxPort = 65535
	return ((grpcPort-1+ZapPortOffset)%maxPort+maxPort)%maxPort + 1
}

// GrpcPortFromZapPort is the exact inverse of ZapPort over [1, 65535].
// Given a bound ZAP listener port (including low ephemeral ports < 20000), it
// returns the unique valid gRPC port in [1, 65535] whose ZapPort equals zapPort,
// preventing negative port underflow.
func GrpcPortFromZapPort(zapPort int) int {
	const maxPort = 65535
	return ((zapPort-1-ZapPortOffset)%maxPort+maxPort)%maxPort + 1
}

// ToFilerZapAddress returns the address of the filer's native ZAP transport
// endpoint.
//
// The filer did not gain a ZAP listener alongside its gRPC one -- it replaced
// it. command/filer.go binds this port with transport.ListenStream and the whole
// filer (28 unary + 5 streaming RPCs) answers over ZAP there; no
// RegisterHanzoFilerServer exists in this tree. The port therefore kept its old
// number while its protocol changed, which is why the address was still being
// reached for as ToGrpcAddress(): the name outlived the thing it named. A gRPC
// client that dials it does not get a service-name error, it gets its HTTP/2
// preface reset, because nothing there speaks gRPC.
//
// Callers wanting the filer over ZAP should say so. This is that name.
//
// Note the offset differs from ToMasterZapAddress/ToIamZapAddress deliberately:
// those add a NEW ZAP listener at ZapPort(grpcPort) while a legacy gRPC listener
// still serves raft, so they sit one offset further out. The filer, having
// finished its migration, is simply here.
func (sa ServerAddress) ToFilerZapAddress() string {
	return sa.ToGrpcAddress()
}

// ToIamZapAddress returns the address of the filer's IAM ZAP transport
// endpoint. The IAM service no longer rides the shared gRPC port; it serves on
// its own ZAP listener at ZapPort(grpcPort), the same deterministic offset
// convention used to derive the gRPC port from the HTTP port. Client and server
// both compute it from the filer address, so they stay in agreement without
// extra configuration.
func (sa ServerAddress) ToIamZapAddress() string {
	grpcAddr := sa.ToGrpcAddress()
	host, port, err := hostAndPort(grpcAddr)
	if err != nil {
		return grpcAddr
	}
	return util.JoinHostPort(host, ZapPort(int(port)))
}

// ToMasterZapAddress returns the address of the master's native ZAP transport
// endpoint. The master serves its unary RPCs over zap-proto on its own ZAP
// listener at ZapPort(grpcPort), the same deterministic offset convention used
// for the IAM ZAP endpoint. Client and server both derive it from the master
// address, so they agree without extra configuration. The legacy gRPC listener
// still serves raft and the streaming RPCs during the strangler.
func (sa ServerAddress) ToMasterZapAddress() string {
	grpcAddr := sa.ToGrpcAddress()
	host, port, err := hostAndPort(grpcAddr)
	if err != nil {
		return grpcAddr
	}
	return util.JoinHostPort(host, ZapPort(int(port)))
}

// ToHost returns the host part only, without any port information.
func (sa ServerAddress) ToHost() string {
	httpAddr := sa.ToHttpAddress()

	host, _, err := net.SplitHostPort(httpAddr)
	if err == nil {
		return host
	}

	// Fallback: if parsing fails, it's likely a host without a port.
	// Handle bracketed IPv6 (e.g., "[::1]" without port) by trimming brackets.
	if strings.HasPrefix(httpAddr, "[") && strings.HasSuffix(httpAddr, "]") {
		return httpAddr[1 : len(httpAddr)-1]
	}
	return httpAddr
}

// LookUp may return an error for some records along with successful lookups - make sure you do not
// discard `addresses` even if `err == nil`
func (r ServerSrvAddress) LookUp() (addresses []ServerAddress, err error) {
	_, records, lookupErr := net.LookupSRV("", "", string(r))
	if lookupErr != nil {
		err = fmt.Errorf("lookup SRV address %s: %v", r, lookupErr)
	}
	for _, srv := range records {
		address := fmt.Sprintf("%s:%d", srv.Target, srv.Port)
		addresses = append(addresses, ServerAddress(address))
	}
	return
}

// ToServiceDiscovery expects one of: a comma-separated list of ip:port, like
//
//	10.0.0.1:9999,10.0.0.2:24:9999
//
// OR an SRV Record prepended with 'dnssrv+', like:
//
//	dnssrv+_grpc._tcp.master.consul
//	dnssrv+_grpc._tcp.headless.default.svc.cluster.local
//	dnssrv+hanzo-master.master.consul
func (sa ServerAddresses) ToServiceDiscovery() (sd *ServerDiscovery) {
	sd = &ServerDiscovery{}
	prefix := "dnssrv+"
	if strings.HasPrefix(string(sa), prefix) {
		trimmed := strings.TrimPrefix(string(sa), prefix)
		srv := ServerSrvAddress(trimmed)
		sd.srvRecord = &srv
	} else {
		sd.list = sa.ToAddresses()
	}
	return
}

func (sa ServerAddresses) ToAddresses() (addresses []ServerAddress) {
	parts := strings.Split(string(sa), ",")
	for _, address := range parts {
		if address != "" {
			addresses = append(addresses, ServerAddress(address))
		}
	}
	return
}

func (sa ServerAddresses) ToAddressMap() (addresses map[string]ServerAddress) {
	addresses = make(map[string]ServerAddress)
	for _, address := range sa.ToAddresses() {
		addresses[string(address)] = address
	}
	return
}

func ToAddressStrings(addresses []ServerAddress) []string {
	var strings []string
	for _, addr := range addresses {
		strings = append(strings, string(addr))
	}
	return strings
}

func ParseUrl(input string) (address ServerAddress, path string, err error) {
	if !strings.HasPrefix(input, "http://") {
		return "", "", fmt.Errorf("url %s needs prefix 'http://'", input)
	}
	input = input[7:]
	pathSeparatorIndex := strings.Index(input, "/")
	hostAndPorts := input
	if pathSeparatorIndex > 0 {
		path = input[pathSeparatorIndex:]
		hostAndPorts = input[0:pathSeparatorIndex]
	}
	commaSeparatorIndex := strings.Index(input, ":")
	if commaSeparatorIndex < 0 {
		err = fmt.Errorf("port should be specified in %s", input)
		return
	}
	address = ServerAddress(hostAndPorts)
	return
}
