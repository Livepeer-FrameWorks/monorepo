package storage

import "testing"

func TestPlanServerMultipart(t *testing.T) {
	const gib, tib = int64(1) << 30, int64(1) << 40
	for _, tc := range []struct {
		name      string
		size      int64
		partSize  int64
		partCount int
	}{
		{"one byte", 1, ServerPartSize, 1},
		{"exactly one part", ServerPartSize, ServerPartSize, 1},
		{"one byte over one part", ServerPartSize + 1, ServerPartSize, 2},
		{"production recording that a single PUT refused", 5_549_703_522, ServerPartSize, 83},
		{"exact multiple of the part size", 100 * ServerPartSize, ServerPartSize, 100},
		{"largest object at the smallest part size", MaxServerParts * ServerPartSize, ServerPartSize, MaxServerParts},
		{"one byte more grows the parts", MaxServerParts*ServerPartSize + 1, ServerPartSize + 1<<20, 985},
		{"500 GiB", 500 * gib, 512 << 20, 1000},
		{"largest supported object", MaxServerParts * MaxPartSize, MaxPartSize, MaxServerParts},
	} {
		t.Run(tc.name, func(t *testing.T) {
			partSize, partCount, ok := PlanServerMultipart(tc.size)
			if !ok || partSize != tc.partSize || partCount != tc.partCount {
				t.Fatalf("PlanServerMultipart(%d) = %d, %d, %v; want %d, %d, true", tc.size, partSize, partCount, ok, tc.partSize, tc.partCount)
			}
			if covered := partSize * int64(partCount); covered < tc.size || covered-partSize >= tc.size {
				t.Fatalf("%d parts of %d bytes do not end inside the last part of %d bytes", partCount, partSize, tc.size)
			}
		})
	}
	for _, size := range []int64{-1, 0, MaxServerParts*MaxPartSize + 1, 5 * tib} {
		if _, _, ok := PlanServerMultipart(size); ok {
			t.Errorf("PlanServerMultipart(%d) accepted an unsupported size", size)
		}
	}
	// R2 limits one request to 5 GiB minus 5 MiB, Hetzner to 5 GB.
	for name, limit := range map[string]int64{"R2": 5*gib - 5<<20, "Hetzner": 5_000_000_000} {
		if MaxPartSize >= limit {
			t.Errorf("a part of %d bytes reaches the %s limit of %d", MaxPartSize, name, limit)
		}
	}
}
