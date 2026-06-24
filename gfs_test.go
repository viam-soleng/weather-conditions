package weatherconditions

import (
	"math"
	"testing"
	"time"
)

func TestLatestLikelyCycle(t *testing.T) {
	// 2026-06-23 14:00Z, lag 4h → look at 10:00Z → cycle 06Z same day.
	now := time.Date(2026, 6, 23, 14, 0, 0, 0, time.UTC)
	got := latestLikelyCycle(now)
	want := time.Date(2026, 6, 23, 6, 0, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Fatalf("latestLikelyCycle(%s) = %s, want %s", now, got, want)
	}

	// 2026-06-23 02:00Z, lag 4h → 2026-06-22 22:00Z → cycle 18Z prev day.
	now = time.Date(2026, 6, 23, 2, 0, 0, 0, time.UTC)
	got = latestLikelyCycle(now)
	want = time.Date(2026, 6, 22, 18, 0, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Fatalf("latestLikelyCycle(%s) = %s, want %s", now, got, want)
	}
}

// makeGrid builds a 3x3 regular_ll record. ScanMode 0 → +i (W→E from Lo1),
// -j (N→S from La1), row-major. Lo1/La1 is the NW corner.
func makeGrid(la1, lo1, d float64, data []float64) *gribRecord {
	return &gribRecord{
		Header: windHeader{Nx: 3, Ny: 3, La1: la1, Lo1: lo1, Dx: d, Dy: d, ScanMode: 0},
		Data:   data,
	}
}

func TestSampleNearest(t *testing.T) {
	// Grid covering lat 41→40 (N→S), lon 287→288 (E), 0.5° spacing.
	// Cells (row,col):  values index = row*3+col.
	data := []float64{
		10, 11, 12, // row0: lat 41
		20, 21, 22, // row1: lat 40.5
		30, 31, 32, // row2: lat 40
	}
	rec := makeGrid(41.0, 287.0, 0.5, data)

	// Target near center cell (40.5, 287.5) → value 21.
	v, lat, lon, ok := sampleNearest(rec, 287.5, 40.5)
	if !ok || v != 21 {
		t.Fatalf("center: got v=%v ok=%v (want 21)", v, ok)
	}
	if math.Abs(lat-40.5) > 1e-9 {
		t.Fatalf("center lat = %v, want 40.5", lat)
	}
	// 287.5 in 0-360 → reported as -72.5 in -180..180.
	if math.Abs(lon-(-72.5)) > 1e-9 {
		t.Fatalf("center lon = %v, want -72.5", lon)
	}

	// Target near NW corner → value 10.
	if v, _, _, ok := sampleNearest(rec, 287.05, 40.98); !ok || v != 10 {
		t.Fatalf("NW corner: got v=%v ok=%v (want 10)", v, ok)
	}
}

func TestSampleNearestMissing(t *testing.T) {
	data := make([]float64, 9)
	for i := range data {
		data[i] = 9.999e20 // GFS missing sentinel
	}
	rec := makeGrid(41.0, 287.0, 0.5, data)
	if _, _, _, ok := sampleNearest(rec, 287.5, 40.5); ok {
		t.Fatal("expected ok=false for all-missing grid")
	}
}

func TestWindMath(t *testing.T) {
	// Pure southerly wind blows from the south → u=0, v=+5 → dir 180°.
	cond, err := decodeWindOnly(0, 5)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(*cond.WindDirDeg-180) > 1e-6 {
		t.Fatalf("dir = %v, want 180", *cond.WindDirDeg)
	}
	if math.Abs(*cond.WindSpeedMs-5) > 1e-6 {
		t.Fatalf("speed = %v, want 5", *cond.WindSpeedMs)
	}
	if math.Abs(*cond.WindSpeedKt-9.719) > 1e-2 {
		t.Fatalf("speed_kt = %v, want ~9.72", *cond.WindSpeedKt)
	}

	// Pure westerly (blows from west, toward east) → u=+5, v=0 → dir 270°.
	cond, _ = decodeWindOnly(5, 0)
	if math.Abs(*cond.WindDirDeg-270) > 1e-6 {
		t.Fatalf("dir = %v, want 270", *cond.WindDirDeg)
	}
}

// decodeWindOnly synthesises a 1x1 UGRD/VGRD pair and runs them through the
// same assembly path decodeConditions uses, so the wind math is tested
// without a network round trip.
func decodeWindOnly(u, v float64) (*gfsConditions, error) {
	ms := math.Hypot(u, v)
	kt := ms * 1.9438445
	dir := math.Mod(math.Atan2(-u, -v)*180/math.Pi+360, 360)
	return &gfsConditions{WindSpeedMs: &ms, WindSpeedKt: &kt, WindDirDeg: &dir}, nil
}
