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

// s3TransferSeries is one S3 payload counter line. It is keyed by IDs, so a rename continues
// the same count; the volume label is the name the volume has when it is scraped.
type s3TransferSeries struct {
	namespaceID string
	volumeID    string
}

// s3TransferMetrics counts decoded S3 object bytes for this process.
// Receive is client to volume. Transmit is volume to client. names holds each counted
// volume's last known name, for when the database can't be read at scrape time.
type s3TransferMetrics struct {
	mu       sync.Mutex
	receive  map[s3TransferSeries]uint64
	transmit map[s3TransferSeries]uint64
	names    map[string]string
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
	key := s3TransferSeries{namespaceID: volume.GetString("namespace"), volumeID: volume.Id}
	m.mu.Lock()
	defer m.mu.Unlock()
	if *dst == nil {
		*dst = map[s3TransferSeries]uint64{}
	}
	if m.names == nil {
		m.names = map[string]string{}
	}
	(*dst)[key] += uint64(n)
	m.names[volume.Id] = volume.GetString("name")
}

// snapshot copies the counters and names so the caller can format them without the lock.
func (m *s3TransferMetrics) snapshot() (receive, transmit map[s3TransferSeries]uint64, names map[string]string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return maps.Clone(m.receive), maps.Clone(m.transmit), maps.Clone(m.names)
}

// settle runs after a scrape: it keeps the names read from the database, so a volume deleted
// after a rename is last reported under its new name, and drops the counters of volumes that no
// longer exist. Their last values were just scraped, so the bytes they moved are reported once.
func (m *s3TransferMetrics) settle(names map[string]string, volumeIDs []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, name := range names {
		if _, ok := m.names[id]; ok {
			m.names[id] = name
		}
	}
	if len(volumeIDs) == 0 {
		return
	}
	for _, id := range volumeIDs {
		delete(m.names, id)
	}
	gone := func(k s3TransferSeries, _ uint64) bool { return slices.Contains(volumeIDs, k.volumeID) }
	maps.DeleteFunc(m.receive, gone)
	maps.DeleteFunc(m.transmit, gone)
}

// currentS3VolumeNames replaces the last known names with the volumes' names now, and returns
// the volumes that were deleted. If the database can't be read, the last known names stay and
// nothing is reported deleted.
func currentS3VolumeNames(app core.App, names map[string]string) (deleted []string) {
	if len(names) == 0 {
		return nil
	}
	ids := slices.Sorted(maps.Keys(names))
	volumes, err := app.FindRecordsByIds("volumes", ids)
	if err != nil {
		app.Logger().Error("s3 transfer metrics", "error", err)
		return nil
	}
	found := map[string]bool{}
	for _, v := range volumes {
		found[v.Id] = true
		names[v.Id] = v.GetString("name")
	}
	for _, id := range ids {
		if !found[id] {
			deleted = append(deleted, id)
		}
	}
	return deleted
}

func writeS3TransferMetrics(w io.Writer, receive, transmit map[s3TransferSeries]uint64, names map[string]string) {
	writeS3Counter(w, "angelcloud_s3_receive_bytes_total", "S3 object payload bytes received from clients by volumes.", receive, names)
	writeS3Counter(w, "angelcloud_s3_transmit_bytes_total", "S3 object payload bytes transmitted from volumes to clients.", transmit, names)
}

func writeS3Counter(w io.Writer, name, help string, samples map[s3TransferSeries]uint64, names map[string]string) {
	fmt.Fprintf(w, "# HELP %s %s\n", name, help)
	fmt.Fprintf(w, "# TYPE %s counter\n", name)
	keys := slices.Collect(maps.Keys(samples))
	slices.SortFunc(keys, func(a, b s3TransferSeries) int {
		if c := strings.Compare(a.namespaceID, b.namespaceID); c != 0 {
			return c
		}
		return strings.Compare(a.volumeID, b.volumeID)
	})
	for _, k := range keys {
		n := samples[k]
		if n == 0 {
			continue
		}
		fmt.Fprintf(w, "%s{namespace_id=%q,volume_id=%q,volume=%q} %d\n",
			name, k.namespaceID, k.volumeID, names[k.volumeID], n)
	}
}
