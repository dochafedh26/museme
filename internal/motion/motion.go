// Package motion computes human-like cursor trajectories: eased
// cubic-Bezier paths with a slight perpendicular bow, duration scaled
// by distance (Fitts-like). Pure math, unit-tested; the tray executes
// the points via SendInput at ~100 steps/sec.
package motion

import "math"

type Point struct{ X, Y int }

// DurationMs scales travel time with distance: short hops ~150ms,
// across a 1920px screen ~600ms.
func DurationMs(distance float64) int {
	if distance <= 0 {
		return 0
	}
	ms := 100 + 90*math.Log2(distance/40+1)
	if ms < 140 {
		ms = 140
	}
	if ms > 650 {
		ms = 650
	}
	return int(ms)
}

func easeInOut(t float64) float64 {
	if t < 0.5 {
		return 4 * t * t * t
	}
	u := -2*t + 2
	return 1 - u*u*u/2
}

// Trajectory returns points from (x1,y1) to (x2,y2) at stepHz for
// durationMs. First point is the start, last point is exactly the
// target, progress along the path is monotonic (eased parameter).
func Trajectory(x1, y1, x2, y2, durationMs, stepHz int) []Point {
	if durationMs <= 0 || stepHz <= 0 {
		return []Point{{x2, y2}}
	}
	steps := durationMs * stepHz / 1000
	if steps < 2 {
		steps = 2
	}
	dx, dy := float64(x2-x1), float64(y2-y1)
	dist := math.Hypot(dx, dy)
	if dist < 1 {
		return []Point{{x2, y2}}
	}
	// Control points bowed perpendicular to travel, more on long moves.
	bow := math.Min(dist*0.08, 60)
	px, py := -dy/dist*bow, dx/dist*bow
	c1x, c1y := float64(x1)+dx*0.3+px, float64(y1)+dy*0.3+py
	c2x, c2y := float64(x1)+dx*0.7+px*0.6, float64(y1)+dy*0.7+py*0.6
	pts := make([]Point, 0, steps+1)
	for i := 0; i <= steps; i++ {
		t := easeInOut(float64(i) / float64(steps))
		u := 1 - t
		x := u*u*u*float64(x1) + 3*u*u*t*c1x + 3*u*t*t*c2x + t*t*t*float64(x2)
		y := u*u*u*float64(y1) + 3*u*u*t*c1y + 3*u*t*t*c2y + t*t*t*float64(y2)
		pts = append(pts, Point{int(math.Round(x)), int(math.Round(y))})
	}
	pts[0] = Point{x1, y1}
	pts[len(pts)-1] = Point{x2, y2}
	return pts
}
