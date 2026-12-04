package proxy

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"
	"unsafe"

	"github.com/kavachlabs/kavach/journal"
)

// KVRING02 binary layout constants matching sdk/kavach-go/ring/codec.go,
// internal/recstream/ring.go, and include/kavach/daemon/shm_consumer.hpp byte-for-byte.
const (
	RingMagic           = "KVRING02"
	RingHeaderBytes     = 65536
	MinRingCapacity     = 65536
	DefaultRingCapacity = 8 << 20
	OffsetMagic         = 0
	OffsetCapacity      = 8
	OffsetWrite         = 64
	OffsetRead          = 128
	MaxFrameLen         = (16 << 20) + 65536
	ProtocolVersion     = 1
)

// FrameKind identifies the outer uvarint-framed record stream envelope.
type FrameKind uint8

const (
	FrameOpen     FrameKind = 0x01
	FrameRecord   FrameKind = 0x02
	FrameStepEnd  FrameKind = 0x03
	FrameFacts    FrameKind = 0x04
	FrameSnapshot FrameKind = 0x05
	FrameFlush    FrameKind = 0x06
	FrameClose    FrameKind = 0x07
)

// RecordType identifies the inner record type of a FrameRecord payload.
type RecordType uint8

const (
	RecordInput       RecordType = 0x01
	RecordClock       RecordType = 0x02
	RecordRand        RecordType = 0x03
	RecordOutput      RecordType = 0x04
	RecordMarker      RecordType = 0x05
	RecordSnapshot    RecordType = 0x06
	RecordGateway     RecordType = 0x07
	RecordEnvironment RecordType = 0x08
	RecordConfig      RecordType = 0x09
)

const (
	FlagCritical uint8 = 1 << 0
	ScopeRemote  uint8 = 0
	ScopeLocal   uint8 = 1
)

// OpenMeta is the JSON object encoded inside FrameOpen (SPEC §10.2).
type OpenMeta struct {
	Protocol  int    `json:"protocol"`
	Service   string `json:"service"`
	Start     string `json:"start"`
	Producer  string `json:"producer,omitempty"`
	Handler   string `json:"handler,omitempty"`
	Snapshots bool   `json:"snapshots"`
	Ring      int    `json:"ring,omitempty"`
	RingPath  string `json:"ring_path,omitempty"`
}

// ShmRing is a lock-free KVRING02 shared-memory ring buffer matching
// kavach::daemon::ShmRingConsumer byte-for-byte.
type ShmRing struct {
	mem     []byte
	data    []byte
	cap     uint64
	mask    uint64
	write   *atomic.Uint64
	read    *atomic.Uint64
	dropped atomic.Uint64
	closed  atomic.Bool
	path    string
}

func isValidRingCapacity(cap uint64) bool {
	return cap >= MinRingCapacity && (cap&(cap-1)) == 0
}

// CreateRing creates and initializes a KVRING02 ring file at path.
func CreateRing(path string, capacity uint64) (*ShmRing, error) {
	if capacity == 0 {
		capacity = DefaultRingCapacity
	}
	if !isValidRingCapacity(capacity) {
		return nil, fmt.Errorf("proxy ring: capacity %d must be power of two >= %d", capacity, MinRingCapacity)
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("proxy ring: mkdir %s: %w", dir, err)
		}
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("proxy ring: create %s: %w", path, err)
	}
	defer f.Close()

	total := int64(RingHeaderBytes) + int64(capacity)
	if err := f.Truncate(total); err != nil {
		return nil, fmt.Errorf("proxy ring: truncate %s: %w", path, err)
	}
	mem, err := syscall.Mmap(int(f.Fd()), 0, int(total), syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	if err != nil {
		return nil, fmt.Errorf("proxy ring: mmap %s: %w", path, err)
	}
	clear(mem[:RingHeaderBytes])
	copy(mem[OffsetMagic:], RingMagic)
	binary.LittleEndian.PutUint64(mem[OffsetCapacity:], capacity)
	return newShmRingFromMem(mem, capacity, path), nil
}

// OpenRing opens an existing KVRING02 shared-memory ring file and validates its header.
func OpenRing(path string) (*ShmRing, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("proxy ring: open %s: %w", path, err)
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("proxy ring: stat %s: %w", path, err)
	}
	if st.Size() < RingHeaderBytes+MinRingCapacity {
		return nil, fmt.Errorf("proxy ring: file %s too small (%d bytes)", path, st.Size())
	}
	hdr, err := syscall.Mmap(int(f.Fd()), 0, RingHeaderBytes, syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		return nil, fmt.Errorf("proxy ring: mmap header %s: %w", path, err)
	}
	magic := string(hdr[OffsetMagic : OffsetMagic+len(RingMagic)])
	capVal := binary.LittleEndian.Uint64(hdr[OffsetCapacity:])
	_ = syscall.Munmap(hdr)

	if magic != RingMagic {
		return nil, fmt.Errorf("proxy ring: invalid magic %q", magic)
	}
	if !isValidRingCapacity(capVal) || uint64(st.Size()-RingHeaderBytes) < capVal {
		return nil, fmt.Errorf("proxy ring: invalid capacity %d for size %d", capVal, st.Size())
	}
	total := int(RingHeaderBytes + capVal)
	mem, err := syscall.Mmap(int(f.Fd()), 0, total, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	if err != nil {
		return nil, fmt.Errorf("proxy ring: mmap %s: %w", path, err)
	}
	return newShmRingFromMem(mem, capVal, path), nil
}

// OpenOrCreateRing attaches to an existing valid KVRING02 ring or creates a new one.
func OpenOrCreateRing(path string, capacity uint64) (*ShmRing, error) {
	if st, err := os.Stat(path); err == nil && st.Size() >= RingHeaderBytes+MinRingCapacity {
		if r, err := OpenRing(path); err == nil {
			return r, nil
		}
	}
	return CreateRing(path, capacity)
}

func newShmRingFromMem(mem []byte, capacity uint64, path string) *ShmRing {
	return &ShmRing{
		mem:   mem,
		data:  mem[RingHeaderBytes : RingHeaderBytes+capacity],
		cap:   capacity,
		mask:  capacity - 1,
		write: (*atomic.Uint64)(unsafe.Pointer(&mem[OffsetWrite])),
		read:  (*atomic.Uint64)(unsafe.Pointer(&mem[OffsetRead])),
		path:  path,
	}
}

func (g *ShmRing) Capacity() uint64    { return g.cap }
func (g *ShmRing) Path() string        { return g.path }
func (g *ShmRing) WriteCursor() uint64 { return g.write.Load() }
func (g *ShmRing) ReadCursor() uint64  { return g.read.Load() }
func (g *ShmRing) Dropped() uint64     { return g.dropped.Load() }

// TryPublish performs a non-blocking, drop-on-full atomic publish into the ring.
func (g *ShmRing) TryPublish(p []byte) (bool, uint64) {
	if len(p) == 0 {
		return true, 0
	}
	if g == nil || g.closed.Load() {
		return false, 0
	}
	w := g.write.Load()
	r := g.read.Load()
	used := w - r
	n := uint64(len(p))
	if used > g.cap || n > g.cap-used {
		g.dropped.Add(1)
		return false, used
	}
	pos := w & g.mask
	first := g.cap - pos
	if first >= n {
		copy(g.data[pos:pos+n], p)
	} else {
		copy(g.data[pos:], p[:first])
		copy(g.data[:n-first], p[first:])
	}
	g.write.Store(w + n)
	return true, used + n
}

// PollOnce drains unread bytes from the ring and advances the read cursor.
func (g *ShmRing) PollOnce() ([]byte, error) {
	if g == nil || g.closed.Load() {
		return nil, errors.New("proxy ring: closed")
	}
	w := g.write.Load()
	r := g.read.Load()
	if w < r {
		return nil, errors.New("proxy ring: write cursor moved backwards")
	}
	avail := w - r
	if avail > g.cap {
		return nil, fmt.Errorf("proxy ring: unread bytes %d exceed capacity %d", avail, g.cap)
	}
	if avail == 0 {
		return nil, nil
	}
	out := make([]byte, avail)
	pos := r & g.mask
	first := g.cap - pos
	if first >= avail {
		copy(out, g.data[pos:pos+avail])
	} else {
		copy(out[:first], g.data[pos:])
		copy(out[first:], g.data[:avail-first])
	}
	g.read.Store(w)
	return out, nil
}

func (g *ShmRing) Close() error {
	if g == nil || !g.closed.CompareAndSwap(false, true) {
		return nil
	}
	return syscall.Munmap(g.mem)
}

// --- Frame Encoding ---

func appendBytes(dst, b []byte) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(b)))
	return append(dst, b...)
}

func appendString(dst []byte, s string) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(s)))
	return append(dst, s...)
}

// AppendFrame appends a uvarint-length-prefixed frame (kind + payload) to dst.
func AppendFrame(dst []byte, kind FrameKind, payload []byte) []byte {
	dst = binary.AppendUvarint(dst, uint64(1+len(payload)))
	dst = append(dst, byte(kind))
	return append(dst, payload...)
}

// AppendOpenFrame appends a FrameOpen frame with JSON-encoded OpenMeta.
func AppendOpenFrame(dst []byte, meta OpenMeta) ([]byte, error) {
	if meta.Protocol == 0 {
		meta.Protocol = ProtocolVersion
	}
	if meta.Start == "" {
		meta.Start = journal.StartGenesis
	}
	b, err := json.Marshal(meta)
	if err != nil {
		return dst, err
	}
	return AppendFrame(dst, FrameOpen, b), nil
}

// AppendFactsFrame appends a FrameFacts frame holding environment facts.
func AppendFactsFrame(dst []byte, facts []journal.Fact) []byte {
	var body []byte
	body = binary.AppendUvarint(body, uint64(len(facts)))
	for _, f := range facts {
		body = appendString(body, f.Key)
		body = append(body, f.Form)
		body = appendBytes(body, f.Value)
	}
	return AppendFrame(dst, FrameFacts, body)
}

// AppendStepEndFrame appends a FrameStepEnd frame ([0x01, 0x03]).
func AppendStepEndFrame(dst []byte) []byte {
	return AppendFrame(dst, FrameStepEnd, nil)
}

// AppendFlushFrame appends a FrameFlush frame.
func AppendFlushFrame(dst []byte, durable bool) []byte {
	b := byte(0)
	if durable {
		b = 1
	}
	return AppendFrame(dst, FrameFlush, []byte{b})
}

// AppendCloseFrame appends a FrameClose frame ([0x01, 0x07]).
func AppendCloseFrame(dst []byte) []byte {
	return AppendFrame(dst, FrameClose, nil)
}

// AppendRecordFrame encodes a journal.Record as a FrameRecord frame matching
// sdk/kavach-go/ring/codec.go and shm_consumer.hpp byte-for-byte.
func AppendRecordFrame(dst []byte, r journal.Record) ([]byte, error) {
	if r.Type == 0 || r.Type == journal.TypeEnvironment {
		return dst, fmt.Errorf("proxy ring: record type 0x%02x cannot be sent in FrameRecord", uint8(r.Type))
	}
	flags := r.Flags
	switch r.Type {
	case journal.TypeGateway, journal.TypeConfig:
		flags |= FlagCritical
	}
	if flags&^FlagCritical != 0 {
		return dst, fmt.Errorf("proxy ring: invalid record flags 0x%02x", flags)
	}
	start := len(dst)
	dst = append(dst, 0, byte(FrameRecord), byte(r.Type), flags)
	var err error
	dst, err = journal.AppendPayload(dst, r)
	if err != nil {
		return dst[:start], err
	}
	flen := len(dst) - start - 1
	if flen > MaxFrameLen {
		return dst[:start], fmt.Errorf("proxy ring: frame length %d exceeds max %d", flen, MaxFrameLen)
	}
	if flen < 0x80 {
		dst[start] = byte(flen)
		return dst, nil
	}
	var hdr [binary.MaxVarintLen64]byte
	k := binary.PutUvarint(hdr[:], uint64(flen))
	dst = append(dst, hdr[:k-1]...)
	copy(dst[start+k:], dst[start+1:len(dst)-(k-1)])
	copy(dst[start:], hdr[:k])
	return dst, nil
}

// Frame is one decoded frame from a KVRING02 ring or stream.
type Frame struct {
	Kind    FrameKind
	Payload []byte
}

// FrameDecoder decodes KVRING02 uvarint frames, mirroring FrameStreamDecoder in shm_consumer.hpp.
type FrameDecoder struct {
	pending    []byte
	frames     []Frame
	activeStep bool
	closed     bool
}

// Feed appends bytes and validates frame state transitions.
func (d *FrameDecoder) Feed(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	d.pending = append(d.pending, p...)
	count := 0
	off := 0
	for off < len(d.pending) {
		rem := d.pending[off:]
		flen, hdr := binary.Uvarint(rem)
		if hdr == 0 {
			break
		}
		if hdr < 0 || flen == 0 || flen > MaxFrameLen {
			return count, errors.New("proxy ring: invalid frame length")
		}
		if uint64(len(rem)-hdr) < flen {
			break
		}
		if d.closed {
			return count, errors.New("proxy ring: unexpected frame after close")
		}
		rk := FrameKind(rem[hdr])
		if rk < FrameOpen || rk > FrameClose {
			return count, fmt.Errorf("proxy ring: unknown frame kind 0x%02x", uint8(rk))
		}
		body := rem[hdr+1 : hdr+int(flen)]
		switch rk {
		case FrameOpen:
			if !utf8.Valid(body) {
				return count, errors.New("proxy ring: open frame not valid UTF-8")
			}
		case FrameRecord:
			if len(body) < 2 || body[0] == 0 || RecordType(body[0]) == RecordEnvironment || (body[1]&^FlagCritical) != 0 {
				return count, errors.New("proxy ring: invalid record frame")
			}
			if RecordType(body[0]) == RecordInput {
				if d.activeStep {
					return count, errors.New("proxy ring: nested input without step_end")
				}
				d.activeStep = true
			}
		case FrameStepEnd:
			if len(body) != 0 || !d.activeStep {
				return count, errors.New("proxy ring: invalid step_end")
			}
			d.activeStep = false
		case FrameFlush:
			if len(body) != 1 || body[0] > 1 {
				return count, errors.New("proxy ring: invalid flush payload")
			}
		case FrameClose:
			if len(body) != 0 || d.activeStep {
				return count, errors.New("proxy ring: invalid close")
			}
			d.closed = true
		}
		cp := make([]byte, len(body))
		copy(cp, body)
		d.frames = append(d.frames, Frame{Kind: rk, Payload: cp})
		off += hdr + int(flen)
		count++
	}
	if off > 0 {
		d.pending = append(d.pending[:0], d.pending[off:]...)
	}
	return count, nil
}

func (d *FrameDecoder) Frames() []Frame  { return d.frames }
func (d *FrameDecoder) ActiveStep() bool { return d.activeStep }
func (d *FrameDecoder) Closed() bool     { return d.closed }

// RingEmitter publishes KVRING02 step frames and optionally flushes a .kavach capsule.
type RingEmitter struct {
	mu          sync.Mutex
	service     string
	ringPath    string
	outPath     string
	shm         *ShmRing
	stream      io.Writer
	streamClose io.Closer
	buf         []byte

	collectCapsule bool
	records        []journal.Record
	envAdded       bool
	capsules       []string
	flushCount     int

	steps       atomic.Int64
	recordCount atomic.Int64
	dropped     atomic.Uint64
	closed      bool
}

// NewRingEmitter opens/creates a KVRING02 ring (if ringPath != "") and/or stream writer,
// and optionally prepares direct .kavach capsule emission to outPath.
func NewRingEmitter(service, ringPath string, ringSize uint64, outPath string, stream io.Writer) (*RingEmitter, error) {
	if service == "" {
		service = "proxy"
	}
	e := &RingEmitter{
		service:        service,
		ringPath:       ringPath,
		outPath:        outPath,
		stream:         stream,
		buf:            make([]byte, 0, 4096),
		collectCapsule: outPath != "",
	}
	if c, ok := stream.(io.Closer); ok {
		e.streamClose = c
	}

	if ringPath != "" {
		shm, err := OpenOrCreateRing(ringPath, ringSize)
		if err == nil {
			e.shm = shm
		} else {
			if dir := filepath.Dir(ringPath); dir != "" && dir != "." {
				_ = os.MkdirAll(dir, 0o700)
			}
			f, ferr := os.OpenFile(ringPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
			if ferr != nil {
				return nil, fmt.Errorf("proxy ring: open %s: %w (mmap err: %v)", ringPath, ferr, err)
			}
			e.stream = f
			e.streamClose = f
		}
	}

	// Emit FrameOpen if ring is fresh or stream is active.
	if e.shm != nil && e.shm.WriteCursor() == 0 {
		meta := OpenMeta{
			Protocol: ProtocolVersion,
			Service:  service,
			Start:    journal.StartGenesis,
			Producer: "kavach-proxy",
			Ring:     int(e.shm.Capacity()),
			RingPath: ringPath,
		}
		if err := e.writeOpen(meta); err != nil {
			_ = e.Close()
			return nil, err
		}
	} else if e.shm == nil && e.stream != nil {
		meta := OpenMeta{
			Protocol: ProtocolVersion,
			Service:  service,
			Start:    journal.StartGenesis,
			Producer: "kavach-proxy",
		}
		if err := e.writeOpen(meta); err != nil {
			_ = e.Close()
			return nil, err
		}
	}

	return e, nil
}

func (e *RingEmitter) writeOpen(meta OpenMeta) error {
	buf, err := AppendOpenFrame(e.buf[:0], meta)
	if err != nil {
		return err
	}
	e.buf = buf
	return e.publishLocked(buf)
}

func (e *RingEmitter) ensureGenesisEnvLocked() {
	if !e.collectCapsule || e.envAdded {
		return
	}
	e.records = append(e.records, journal.Record{
		Seq:   0,
		Type:  journal.TypeEnvironment,
		Flags: journal.FlagCritical,
		Facts: []journal.Fact{},
	})
	e.envAdded = true
}

// EmitStep atomically emits a complete step: [Clock, Input, interior..., StepEnd].
// This guarantees concurrent connections never interleave nested FrameRecord(Input) frames.
func (e *RingEmitter) EmitStep(clockNanos int64, input journal.Record, interior ...journal.Record) error {
	if e == nil {
		return nil
	}
	if clockNanos == 0 {
		clockNanos = time.Now().UTC().UnixNano()
	}
	input.Type = journal.TypeInput

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil
	}

	clockRec := journal.Record{Type: journal.TypeClock, UnixNanos: clockNanos}
	stepRecs := make([]journal.Record, 0, 2+len(interior))
	stepRecs = append(stepRecs, clockRec, input)
	for _, r := range interior {
		switch r.Type {
		case journal.TypeGateway, journal.TypeConfig, journal.TypeEnvironment:
			r.Flags |= journal.FlagCritical
		}
		stepRecs = append(stepRecs, r)
	}

	if e.shm != nil || e.stream != nil {
		buf := e.buf[:0]
		for _, r := range stepRecs {
			var err error
			buf, err = AppendRecordFrame(buf, r)
			if err != nil {
				return err
			}
		}
		buf = AppendStepEndFrame(buf)
		e.buf = buf
		if err := e.publishLocked(buf); err != nil {
			return err
		}
	}

	if e.collectCapsule {
		e.ensureGenesisEnvLocked()
		for _, r := range stepRecs {
			r.Seq = uint64(len(e.records))
			e.records = append(e.records, r)
		}
	}

	e.steps.Add(1)
	e.recordCount.Add(int64(len(stepRecs)))
	return nil
}

// EmitMarker emits a standalone marker record (outside an active step).
func (e *RingEmitter) EmitMarker(kind, message string, data []byte) error {
	if e == nil {
		return nil
	}
	rec := journal.Record{
		Type:    journal.TypeMarker,
		Flags:   journal.FlagCritical,
		Kind:    kind,
		Message: message,
		Data:    data,
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil
	}
	if e.shm != nil || e.stream != nil {
		buf, err := AppendRecordFrame(e.buf[:0], rec)
		if err != nil {
			return err
		}
		e.buf = buf
		if err := e.publishLocked(buf); err != nil {
			return err
		}
	}
	if e.collectCapsule {
		e.ensureGenesisEnvLocked()
		rec.Seq = uint64(len(e.records))
		e.records = append(e.records, rec)
	}
	e.recordCount.Add(1)
	return nil
}

// FlushCapsule writes accumulated records to outPath as a valid .kavach v0.2 capsule.
// If outPath ends with ".kavach", it writes directly to outPath; otherwise outPath is
// treated as a directory.
func (e *RingEmitter) FlushCapsule() (string, error) {
	if e == nil {
		return "", nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.flushCapsuleLocked()
}

func (e *RingEmitter) flushCapsuleLocked() (string, error) {
	if !e.collectCapsule || len(e.records) == 0 {
		return "", nil
	}
	dest := e.outPath
	if filepath.Ext(dest) != ".kavach" {
		if err := os.MkdirAll(dest, 0o755); err != nil {
			return "", fmt.Errorf("proxy capsule: mkdir %s: %w", dest, err)
		}
		e.flushCount++
		ts := time.Now().UTC().Format("20060102-150405")
		dest = filepath.Join(dest, fmt.Sprintf("%s-%s-%02d.kavach", sanitizeToken(e.service), ts, e.flushCount))
	} else {
		if dir := filepath.Dir(dest); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return "", fmt.Errorf("proxy capsule: mkdir %s: %w", dir, err)
			}
		}
	}
	meta := journal.Meta{
		Service:     e.service,
		Start:       journal.StartGenesis,
		Compression: journal.CompressionZstd,
		Producer:    "kavach-proxy",
		Recorder:    "kavach-proxy",
		RecordedAt:  time.Now().UTC().Format(time.RFC3339Nano),
	}
	if err := journal.WriteFile(dest, meta, e.records); err != nil {
		return "", fmt.Errorf("proxy capsule: write %s: %w", dest, err)
	}
	e.capsules = append(e.capsules, dest)
	if e.shm != nil || e.stream != nil {
		e.buf = AppendFlushFrame(e.buf[:0], true)
		_ = e.publishLocked(e.buf)
	}
	return dest, nil
}

// Close flushes any pending capsule, emits FrameClose, and closes ring/stream handles.
func (e *RingEmitter) Close() error {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil
	}
	var firstErr error
	if _, err := e.flushCapsuleLocked(); err != nil {
		firstErr = err
	}
	if e.shm != nil || e.stream != nil {
		e.buf = AppendCloseFrame(e.buf[:0])
		_ = e.publishLocked(e.buf)
	}
	e.closed = true
	if e.shm != nil {
		if err := e.shm.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if e.streamClose != nil {
		if err := e.streamClose.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (e *RingEmitter) publishLocked(p []byte) error {
	if len(p) == 0 {
		return nil
	}
	if e.shm != nil {
		if ok, _ := e.shm.TryPublish(p); !ok {
			e.dropped.Add(1)
		}
		return nil
	}
	if e.stream != nil {
		_, err := e.stream.Write(p)
		return err
	}
	return nil
}

func (e *RingEmitter) Steps() int64   { return e.steps.Load() }
func (e *RingEmitter) Records() int64 { return e.recordCount.Load() }
func (e *RingEmitter) Dropped() uint64 {
	n := e.dropped.Load()
	if e.shm != nil {
		if d := e.shm.Dropped(); d > n {
			return d
		}
	}
	return n
}

func (e *RingEmitter) Capsules() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]string, len(e.capsules))
	copy(out, e.capsules)
	return out
}

func sanitizeToken(s string) string {
	var out []byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			out = append(out, c)
		} else {
			out = append(out, '-')
		}
	}
	for len(out) > 0 && (out[0] == '-' || out[0] == '_') {
		out = out[1:]
	}
	for len(out) > 0 && (out[len(out)-1] == '-' || out[len(out)-1] == '_') {
		out = out[:len(out)-1]
	}
	if len(out) == 0 {
		return "proxy"
	}
	return string(out)
}
