package command

import (
	"testing"

	"hanzo.ai/s3/s3/pb"
)

func TestPeerIndexIgnoresGrpcPort(t *testing.T) {
	self := pb.ServerAddress("127.0.0.1:9000.19000")
	peers := []pb.ServerAddress{
		"127.0.0.1:9000",
		"127.0.0.1:9002.19002",
		"127.0.0.1:9003.19003",
	}

	if idx := peerIndex(self, peers); idx != 0 {
		t.Fatalf("expected peer index 0 for %q among %+v, got %d", self, peers, idx)
	}
}

func TestCheckPeersAddsSelfWhenGrpcPortMismatches(t *testing.T) {
	self, peers := checkPeers("127.0.0.1", 9000, 19000, "127.0.0.1:9002,127.0.0.1:9003")

	found := false
	for _, peer := range peers {
		if peer.ToHttpAddress() == self.ToHttpAddress() {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected peers %+v to contain self %s by HTTP address", peers, self)
	}
}

func TestCheckPeersCanonicalizesSelfEntry(t *testing.T) {
	self, peers := checkPeers("127.0.0.1", 9000, 19000, "127.0.0.1:9000,127.0.0.1:9002,127.0.0.1:9003")

	for _, peer := range peers {
		if peer.ToHttpAddress() == self.ToHttpAddress() && peer != self {
			t.Fatalf("expected self peer to be canonicalized to %q, got %q", self, peer)
		}
	}
}

func TestCheckPeersDeduplicatesAliasPeers(t *testing.T) {
	_, peers := checkPeers("127.0.0.1", 9000, 19000, "127.0.0.1:9002,127.0.0.1:9002.19002,127.0.0.1:9003")

	if len(peers) != 3 {
		t.Fatalf("expected 3 unique peers after normalization, got %d: %+v", len(peers), peers)
	}

	count9002 := 0
	for _, peer := range peers {
		if peer.ToHttpAddress() == "127.0.0.1:9002" {
			count9002++
			if string(peer) != "127.0.0.1:9002.19002" {
				t.Fatalf("expected canonical peer 127.0.0.1:9002.19002, got %q", peer)
			}
		}
	}
	if count9002 != 1 {
		t.Fatalf("expected one peer for 127.0.0.1:9002, got %d in %+v", count9002, peers)
	}
}

func TestCheckPeersAllowEvenWithQuasar(t *testing.T) {
	self, peers4 := checkPeersAllowEven("10.0.0.19", 9333, 19333, "10.0.0.19:9333,10.0.0.57:9333,10.0.0.235:9333,10.0.0.42:9333", true)
	if len(peers4) != 4 {
		t.Fatalf("expected 4 peers when allowEven=true, got %d: %+v", len(peers4), peers4)
	}
	if string(self) != "10.0.0.19:9333.19333" {
		t.Fatalf("unexpected self address: %q", self)
	}
}

func TestResolveQuasarEndpoints(t *testing.T) {
	t.Setenv("HANZO_QUASAR_ENDPOINTS", "10.0.0.19:2379, 10.0.0.235:2379")
	eps := resolveQuasarEndpoints(nil)
	if len(eps) != 2 || eps[0] != "10.0.0.19:2379" || eps[1] != "10.0.0.235:2379" {
		t.Fatalf("unexpected env endpoints: %+v", eps)
	}
	flagVal := "127.0.0.1:2379"
	epsFlag := resolveQuasarEndpoints(&flagVal)
	if len(epsFlag) != 1 || epsFlag[0] != "127.0.0.1:2379" {
		t.Fatalf("unexpected flag endpoints: %+v", epsFlag)
	}
}

func TestValidateQuasarConfig_FailClosed(t *testing.T) {
	t.Setenv("HANZO_QUASAR_ENDPOINTS", "")
	t.Setenv("HANZO_HA_KINE_ENDPOINTS", "")
	t.Setenv("HANZO_HA_BACKEND", "")

	// Default (not required): empty endpoints allowed.
	eps, err := validateQuasarConfig(nil, nil)
	if err != nil || len(eps) != 0 {
		t.Fatalf("validateQuasarConfig(default) = (%+v, %v), want ([], nil)", eps, err)
	}

	// HANZO_HA_BACKEND=quasar with empty endpoints: MUST fail closed.
	t.Setenv("HANZO_HA_BACKEND", "quasar")
	if _, err := validateQuasarConfig(nil, nil); err == nil {
		t.Fatal("expected validateQuasarConfig to fail closed when HANZO_HA_BACKEND=quasar and endpoints are empty")
	}

	// -quasar.require=true with empty endpoints: MUST fail closed.
	t.Setenv("HANZO_HA_BACKEND", "")
	reqTrue := true
	if _, err := validateQuasarConfig(nil, &reqTrue); err == nil {
		t.Fatal("expected validateQuasarConfig to fail closed when -quasar.require=true and endpoints are empty")
	}

	// Required + endpoints configured: succeeds.
	t.Setenv("HANZO_HA_BACKEND", "quasar")
	t.Setenv("HANZO_QUASAR_ENDPOINTS", "127.0.0.1:2379")
	eps, err = validateQuasarConfig(nil, &reqTrue)
	if err != nil || len(eps) != 1 || eps[0] != "127.0.0.1:2379" {
		t.Fatalf("validateQuasarConfig(required+endpoints) = (%+v, %v), want ([127.0.0.1:2379], nil)", eps, err)
	}
}
