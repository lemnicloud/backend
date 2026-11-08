package platform

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// s3TransferSeries is one S3 payload counter line. volume is the name, so a
// rename starts a new series. volumeID stays stable across that rename.
type s3TransferSeries struct {
	namespaceID string
	volumeID    string
	volume      string
}

// s3TransferMetrics counts decoded S3 object bytes for this process.
// Receive is client to volume. Transmit is volume to client.
type s3TransferMetrics struct {
	mu       sync.Mutex
	receive  map[s3TransferSeries]uint64
	transmit map[s3TransferSeries]uint64
}

func (m *s3TransferMetrics) addReceive(volume *core.Record, n int) {
	m.add(&m.receive, volume, n)
}

func (m *s3TransferMetrics) addTransmit(volume *core.Record, n int) {
	m.add(&m.transmit, volume, n)
}

func (m *s3TransferMetrics) add(dst *map[s3TransferSeries]uint64, volume *core.Record, n int) {
	if volume == nil || n <= 0 {
		return
	}
	key := s3TransferSeries{
		namespaceID: volume.GetString("namespace"),
		volumeID:    volume.Id,
		volume:      volume.GetString("name"),
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if *dst == nil {
		*dst = map[s3TransferSeries]uint64{}
	}
	(*dst)[key] += uint64(n)
}

// snapshot copies both maps so the caller can format them without the lock.
func (m *s3TransferMetrics) snapshot() (receive, transmit map[s3TransferSeries]uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return maps.Clone(m.receive), maps.Clone(m.transmit)
}

func writeS3TransferMetrics(w io.Writer, receive, transmit map[s3TransferSeries]uint64) {
	writeS3Counter(w, "angelcloud_s3_receive_bytes_total", "S3 object payload bytes received from clients by volumes.", receive)
	writeS3Counter(w, "angelcloud_s3_transmit_bytes_total", "S3 object payload bytes transmitted from volumes to clients.", transmit)
}

func writeS3Counter(w io.Writer, name, help string, samples map[s3TransferSeries]uint64) {
	fmt.Fprintf(w, "# HELP %s %s\n", name, help)
	fmt.Fprintf(w, "# TYPE %s counter\n", name)
	keys := slices.Collect(maps.Keys(samples))
	slices.SortFunc(keys, func(a, b s3TransferSeries) int {
		if c := strings.Compare(a.namespaceID, b.namespaceID); c != 0 {
			return c
		}
		if c := strings.Compare(a.volumeID, b.volumeID); c != 0 {
			return c
		}
		return strings.Compare(a.volume, b.volume)
	})
	for _, k := range keys {
		n := samples[k]
		if n == 0 {
			continue
		}
		fmt.Fprintf(w, "%s{namespace_id=%q,volume_id=%q,volume=%q} %d\n",
			name, k.namespaceID, k.volumeID, k.volume, n)
	}
}
