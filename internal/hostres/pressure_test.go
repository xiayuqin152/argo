package hostres

import (
	"os"
	"path/filepath"
	"testing"
)

// FT47-04: the "full avg60" of /proc/pressure/memory, and a clear error when
// the kernel has no PSI or the file has another shape.
func TestReadPressure(t *testing.T) {
	for _, c := range []struct {
		name, file string
		want       float64
		ok         bool
	}{
		{"psi", "some avg10=3.00 avg60=2.50 avg300=0.10 total=10\nfull avg10=9.99 avg60=12.34 avg300=1.00 total=5\n", 12.34, true},
		{"idle", "some avg10=0.00 avg60=0.00 avg300=0.00 total=0\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0\n", 0, true},
		{"no full line", "some avg10=0.00 avg60=0.00 avg300=0.00 total=0\n", 0, false},
		{"bad number", "full avg10=0.00 avg60=x avg300=0.00 total=0\n", 0, false},
		{"no file", "", 0, false},
	} {
		proc := t.TempDir()
		if c.file != "" {
			os.MkdirAll(filepath.Join(proc, "pressure"), 0700)
			os.WriteFile(filepath.Join(proc, "pressure", "memory"), []byte(c.file), 0600)
		}
		got, err := readPressure(proc)
		if (err == nil) != c.ok || got != c.want {
			t.Errorf("%s: %v, %v; want %v ok=%v", c.name, got, err, c.want, c.ok)
		}
	}
}

// The host's own file has the shape the parser expects (probe of the real
// kernel; skipped where there is no PSI).
func TestReadPressureOnThisHost(t *testing.T) {
	if _, err := os.Stat("/proc/pressure/memory"); err != nil {
		t.Skip("no PSI here:", err)
	}
	if v, err := ReadMemoryPressure(); err != nil || v < 0 || v > 100 {
		t.Fatalf("host PSI: %v, %v", v, err)
	}
	m := ReadEndMemory()
	if m == nil || m.FullAvg60 == nil || m.AvailablePercent == nil || *m.AvailablePercent <= 0 || *m.AvailablePercent > 100 {
		t.Fatalf("host reading: %+v", m)
	}
}
