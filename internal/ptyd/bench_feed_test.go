package ptyd

import (
	"bytes"
	"testing"
	"time"
)

var yesChunk = bytes.Repeat([]byte("y\r\n"), 32<<10/3)

func BenchmarkVTFeedYes(b *testing.B) {
	v := newVT()
	b.SetBytes(int64(len(yesChunk)))
	for i := 0; i < b.N; i++ {
		v.Feed(yesChunk)
	}
}

var smallChunk = bytes.Repeat([]byte("y\r\n"), 47)

func BenchmarkVTFeedSmall(b *testing.B) {
	v := newVT()
	for i := 0; i < b.N; i++ {
		v.Feed(smallChunk)
		v.Prune(int64(i))
	}
}

func BenchmarkOutputTimesSmall(b *testing.B) {
	var ts outputTimes
	now := time.Now()
	for i := 0; i < b.N; i++ {
		ts.record(int64(i*141), int64(i*141+141), now)
	}
}
