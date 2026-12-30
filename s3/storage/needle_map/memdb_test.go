package needle_map

import (
	"errors"
	"path/filepath"
	"testing"

	"hanzo.ai/s3/s3/storage/types"
)

func TestMemDbRoundTripAndVisitOrder(t *testing.T) {
	nm := NewMemDb()
	if nm == nil {
		t.Fatal("NewMemDb returned nil")
	}
	defer nm.Close()

	entries := []struct {
		id     uint64
		offset int64
		size   types.Size
	}{
		{30, 8, 100},
		{10, 128, 200},
		{20, 256, 300},
	}
	for _, e := range entries {
		if err := nm.Set(types.Uint64ToNeedleId(e.id), types.ToOffset(e.offset), e.size); err != nil {
			t.Fatalf("Set(%d): %v", e.id, err)
		}
	}

	got, ok := nm.Get(types.Uint64ToNeedleId(20))
	if !ok || got.Offset != types.ToOffset(256) || got.Size != 300 {
		t.Fatalf("Get(20) = (%+v, %v), want offset=256 size=300", got, ok)
	}

	var asc []uint64
	if err := nm.AscendingVisit(func(v NeedleValue) error {
		asc = append(asc, uint64(v.Key))
		return nil
	}); err != nil {
		t.Fatalf("AscendingVisit: %v", err)
	}
	if len(asc) != 3 || asc[0] != 10 || asc[1] != 20 || asc[2] != 30 {
		t.Fatalf("AscendingVisit = %v, want [10 20 30]", asc)
	}

	var desc []uint64
	if err := nm.DescendingVisit(func(v NeedleValue) error {
		desc = append(desc, uint64(v.Key))
		return nil
	}); err != nil {
		t.Fatalf("DescendingVisit: %v", err)
	}
	if len(desc) != 3 || desc[0] != 30 || desc[1] != 20 || desc[2] != 10 {
		t.Fatalf("DescendingVisit = %v, want [30 20 10]", desc)
	}

	stopErr := errors.New("stop")
	if err := nm.AscendingVisit(func(v NeedleValue) error { return stopErr }); !errors.Is(err, stopErr) {
		t.Fatalf("AscendingVisit early stop = %v, want %v", err, stopErr)
	}

	if err := nm.Delete(types.Uint64ToNeedleId(20)); err != nil {
		t.Fatalf("Delete(20): %v", err)
	}
	if _, ok := nm.Get(types.Uint64ToNeedleId(20)); ok {
		t.Fatal("Get(20) after Delete should be absent")
	}

	idxPath := filepath.Join(t.TempDir(), "test.idx")
	if err := nm.SaveToIdx(idxPath); err != nil {
		t.Fatalf("SaveToIdx: %v", err)
	}

	reloaded := NewMemDb()
	defer reloaded.Close()
	if err := reloaded.LoadFromIdx(idxPath); err != nil {
		t.Fatalf("LoadFromIdx: %v", err)
	}
	var keys []uint64
	if err := reloaded.AscendingVisit(func(v NeedleValue) error {
		keys = append(keys, uint64(v.Key))
		return nil
	}); err != nil {
		t.Fatalf("reloaded AscendingVisit: %v", err)
	}
	if len(keys) != 2 || keys[0] != 10 || keys[1] != 30 {
		t.Fatalf("reloaded keys = %v, want [10 30]", keys)
	}
}

func BenchmarkMemDb(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		nm := NewMemDb()

		nid := types.NeedleId(345)
		offset := types.Offset{
			OffsetHigher: types.OffsetHigher{},
			OffsetLower:  types.OffsetLower{},
		}
		nm.Set(nid, offset, 324)
		nm.Close()
	}

}
