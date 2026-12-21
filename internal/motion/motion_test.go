package motion

import (
	"math"
	"testing"
)

func TestTrajectoryEndpointsAndCount(t *testing.T) {
	pts := Trajectory(100, 100, 1500, 700, 600, 100)
	if pts[0] != (Point{100, 100}) || pts[len(pts)-1] != (Point{1500, 700}) {
		t.Fatalf("endpoints wrong: %v ... %v", pts[0], pts[len(pts)-1])
	}
	if len(pts) != 61 {
		t.Fatalf("600ms at 100Hz should be 61 points, got %d", len(pts))
	}
}

func TestTrajectoryMonotonicProgress(t *testing.T) {
	pts := Trajectory(0, 0, 1000, 0, 500, 100)
	prev := -1.0
	for _, p := range pts {
		d := math.Hypot(float64(p.X), float64(p.Y))
		if d < prev-2 { // allow tiny bow wobble in euclidean distance
			t.Fatalf("progress went backwards: %f after %f", d, prev)
		}
		if d > prev {
			prev = d
		}
	}
	if pts[len(pts)-1].X != 1000 {
		t.Fatal("must end exactly on target")
	}
}

func TestDurationScaling(t *testing.T) {
	if DurationMs(0) != 0 {
		t.Fatal("zero distance = zero duration")
	}
	short, long := DurationMs(80), DurationMs(1800)
	if short < 120 || short > 300 {
		t.Fatalf("short hop duration %dms out of expected range", short)
	}
	if long < 450 || long > 650 {
		t.Fatalf("cross-screen duration %dms out of expected range", long)
	}
	if !(short < long) {
		t.Fatal("duration must grow with distance")
	}
}
