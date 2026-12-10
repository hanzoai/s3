package util

import "testing"

func TestMinFreeSpaceHysteresis(t *testing.T) {
	pctLimit := MinFreeSpace{Type: AsPercent, Percent: 5.0}

	// Dropping below 5% triggers low-space state.
	low, _ := pctLimit.IsLowWithHysteresis(0, 4.9, false)
	if !low {
		t.Fatal("expected 4.9% < 5.0% to trigger low-space state")
	}

	// While already low, hovering at 5.0%-6.9% stays low (prevents read-only flapping).
	for _, pct := range []float32{5.0, 5.5, 6.9} {
		stillLow, _ := pctLimit.IsLowWithHysteresis(0, pct, true)
		if !stillLow {
			t.Fatalf("expected %.1f%% to remain low inside +2%% hysteresis band", pct)
		}
	}

	// Reaching >= 7.0% exits low-space state.
	stillLow, _ := pctLimit.IsLowWithHysteresis(0, 7.0, true)
	if stillLow {
		t.Fatal("expected 7.0% >= 5.0%+2.0% to clear low-space state")
	}

	// Byte threshold adds +5% recovery margin when currentlyLow=true.
	const giB = uint64(1024 * 1024 * 1024)
	byteLimit := MinFreeSpace{Type: AsBytes, Bytes: 100 * giB, Raw: "100GiB"}
	if low, _ := byteLimit.IsLowWithHysteresis(101*giB, 0, false); low {
		t.Fatal("expected 101GiB >= 100GiB to not trigger low-space from healthy state")
	}
	if low, _ := byteLimit.IsLowWithHysteresis(103*giB, 0, true); !low {
		t.Fatal("expected 103GiB < 105GiB to stay low inside +5% hysteresis band")
	}
	if low, _ := byteLimit.IsLowWithHysteresis(105*giB, 0, true); low {
		t.Fatal("expected 105GiB >= 100GiB+5% to clear low-space state")
	}
}
