package buf

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"strings"
	"sync/atomic"
)

// ByteBuf defines a byte buffer interface that is NOT concurrent-safe.
//
// Notes:
// - Unless specified otherwise, out-of-bound or invalid operations will panic (preserving the original semantics).
// - Bytes returns a mutable view; writing to the returned slice will mutate the internal buffer.
// - Use BytesCopy to obtain an immutable copy if you need isolation from internal mutations.
type ByteBuf interface {
	io.Writer
	io.Reader
	io.Closer
	io.WriterAt
	ReaderIndex() int
	WriterIndex() int
	MarkReaderIndex() ByteBuf
	ResetReaderIndex() ByteBuf
	MarkWriterIndex() ByteBuf
	ResetWriterIndex() ByteBuf
	Reset() ByteBuf
	Bytes() []byte
	BytesCopy() []byte
	ReadableBytes() int
	Cap() int
	Grow(v int) ByteBuf
	// Compact moves the readable region to the beginning of the buffer and adjusts indices (including marked indices).
	Compact() ByteBuf
	// EnsureCapacity guarantees that at least n bytes of writable space
	// are available. It compacts when sufficient, otherwise it grows
	// the buffer and preserves the active region including marked data.
	EnsureCapacity(n int) ByteBuf
	Skip(v int) ByteBuf
	Clone() ByteBuf
	// AppendByte appends a single byte and returns the ByteBuf for chaining
	AppendByte(c byte) ByteBuf
	WriteBytes(bs []byte) ByteBuf
	WriteString(s string) ByteBuf
	WriteByteBuf(buf ByteBuf) ByteBuf
	// WriteReader appends what reader yields until io.EOF. It panics with a
	// read error, or with io.ErrNoProgress after 100 consecutive reads that
	// return no data and no error. A *bytes.Buffer, *bytes.Reader,
	// *strings.Reader, or a ByteBuf whose type this package defines, has a
	// known length and is read for exactly that length. Any other reader,
	// including another ByteBuf implementation or a wrapper of one, has an
	// unknown length and is read until io.EOF. Before any read, it panics
	// with ErrInsufficientSize if a reader of known length, or the readable
	// bytes of any other ByteBuf, would take the total past math.MaxInt.
	// Appended bytes become readable when it returns or panics,
	// so a reader over this buffer, direct or wrapped, sees only the bytes
	// readable before the call. The reader may read this buffer but must not
	// write to it. A reader of unknown length must not read memory that the
	// call writes into, such as room in the array given to NewSharedByteBuf,
	// because later reads would see what earlier reads wrote.
	WriteReader(reader io.Reader) ByteBuf
	WriteInt16(v int16) ByteBuf
	WriteInt32(v int32) ByteBuf
	WriteInt64(v int64) ByteBuf
	WriteUInt16(v uint16) ByteBuf
	WriteUInt32(v uint32) ByteBuf
	WriteUInt64(v uint64) ByteBuf
	WriteFloat32(v float32) ByteBuf
	WriteFloat64(v float64) ByteBuf
	WriteInt16LE(v int16) ByteBuf
	WriteInt32LE(v int32) ByteBuf
	WriteInt64LE(v int64) ByteBuf
	WriteUInt16LE(v uint16) ByteBuf
	WriteUInt32LE(v uint32) ByteBuf
	WriteUInt64LE(v uint64) ByteBuf
	WriteFloat32LE(v float32) ByteBuf
	WriteFloat64LE(v float64) ByteBuf
	// Standard Go io.ByteWriter interface
	WriteByte(c byte) error
	// MustReadByte reads a single byte and panics if insufficient data (existing behavior)
	MustReadByte() byte
	// Standard Go io.ByteReader interface
	ReadByte() (byte, error)
	ReadBytes(len int) []byte
	ReadByteBuf(len int) ByteBuf
	ReadWriter(writer io.Writer) ByteBuf
	ReadInt16() int16
	ReadInt32() int32
	ReadInt64() int64
	ReadUInt16() uint16
	ReadUInt32() uint32
	ReadUInt64() uint64
	ReadFloat32() float32
	ReadFloat64() float64
	ReadInt16LE() int16
	ReadInt32LE() int32
	ReadInt64LE() int64
	ReadUInt16LE() uint16
	ReadUInt32LE() uint32
	ReadUInt64LE() uint64
	ReadFloat32LE() float32
	ReadFloat64LE() float64
}

var ErrNilObject = errors.New("nil object")
var ErrInsufficientSize = errors.New("insufficient size")
var ErrRefCountUnderflow = errors.New("refcount underflow")

// Slicer is implemented by ByteBufs that expose zero-copy view APIs sharing
// the same backing storage as the parent.
type Slicer interface {
	Slice(from, length int) ByteBuf
	Duplicate() ByteBuf
	ReadSlice(n int) ByteBuf
}

// RefCounted is implemented by ByteBufs that participate in reference
// counted lifecycle management. Fresh buffers start at refcount 1.
type RefCounted interface {
	Retain() ByteBuf
	Release() bool
	RefCnt() int32
}

// newDefaultByteBuf constructs a DefaultByteBuf with refcount 1 and a
// poolIdx of -1 (unpooled).
func newDefaultByteBuf() *DefaultByteBuf {
	b := &DefaultByteBuf{poolIdx: -1}
	b.refcnt.Store(1)
	return b
}

func NewByteBuf(bs []byte) ByteBuf {
	buf := newDefaultByteBuf()
	buf.WriteBytes(bs)
	return buf
}

func NewByteBufString(str string) ByteBuf {
	buf := newDefaultByteBuf()
	buf.WriteString(str)
	return buf
}

func EmptyByteBuf() ByteBuf {
	return newDefaultByteBuf()
}

// NewSharedByteBuf wraps bs without copying. Writes that end within len(bs)
// mutate the original backing array; writes that extend past it detach into
// a freshly allocated array and leave bs, including its spare capacity,
// untouched. WriteReader from a reader of unknown length needs 4 KiB of room
// before each read, so it detaches once less than that remains within
// len(bs), and bytes from earlier reads stay in bs.
func NewSharedByteBuf(bs []byte) ByteBuf {
	buf := newDefaultByteBuf()
	buf.buf = bs
	buf.writerIndex = len(bs)
	return buf
}

type DefaultByteBuf struct {
	buf                                                        []byte
	readerIndex, writerIndex, prevReaderIndex, prevWriterIndex int
	// poolIdx is the sync.Pool size class index this buffer belongs to,
	// or -1 for unpooled buffers (direct allocation or a view created by
	// Slice/Duplicate/ReadSlice). ReleaseByteBuf returns to the pool only
	// when poolIdx >= 0.
	poolIdx int32
	refcnt  atomic.Int32
}

func (b *DefaultByteBuf) Write(p []byte) (n int, err error) {
	pl := len(p)
	if pl == 0 {
		return 0, nil
	}

	b._Prepare(pl)
	copy(b.buf[b.writerIndex:], p)
	b.writerIndex += pl
	return pl, nil
}

func (b *DefaultByteBuf) Read(p []byte) (n int, err error) {
	cpLen := b.ReadableBytes()
	if cpLen == 0 {
		return 0, io.EOF
	}

	if cpLen > len(p) {
		cpLen = len(p)
	}

	copy(p, b.buf[b.readerIndex:b.readerIndex+cpLen])
	b.readerIndex += cpLen
	return cpLen, nil
}

func (b *DefaultByteBuf) WriteAt(p []byte, offset int64) (n int, err error) {
	pl := len(p)
	if pl == 0 {
		return 0, nil
	}

	// Validate offset and prevent int overflow when converting to index
	if offset < 0 || offset > int64(math.MaxInt-pl) {
		panic(ErrInsufficientSize)
	}
	off := int(offset)

	end := off + pl
	reuse := end <= b.Cap()
	if !reuse {
		// Absolute writes must not compact or rebase any index.
		next := make([]byte, b._CapacityFor(end))
		copy(next, b.buf[:b.writerIndex])
		b.buf = next
	}
	copy(b.buf[off:], p)

	// Copy first because the input may itself be a view into the gap.
	if reuse && off > b.writerIndex {
		clear(b.buf[b.writerIndex:off])
	}
	b.writerIndex = max(b.writerIndex, end)
	return pl, nil
}

// Close drops the backing array and clears all indices so the buffer holds
// no storage. Cap() returns 0 afterwards.
func (b *DefaultByteBuf) Close() (err error) {
	b.buf = nil
	b.Reset()
	return nil
}

func (b *DefaultByteBuf) ReaderIndex() int {
	return b.readerIndex
}

func (b *DefaultByteBuf) WriterIndex() int {
	return b.writerIndex
}

// MarkReaderIndex records the reader index. prevReaderIndex stores its
// bitwise complement, so every mark is negative and 0 means no mark.
func (b *DefaultByteBuf) MarkReaderIndex() (result ByteBuf) {
	b.prevReaderIndex = ^b.readerIndex
	return b
}

func (b *DefaultByteBuf) ResetReaderIndex() (result ByteBuf) {
	b.readerIndex = max(^b.prevReaderIndex, 0)
	b.prevReaderIndex = 0
	return b
}

func (b *DefaultByteBuf) MarkWriterIndex() ByteBuf {
	b.prevWriterIndex = b.writerIndex
	return b
}

func (b *DefaultByteBuf) ResetWriterIndex() (result ByteBuf) {
	b.writerIndex = b.prevWriterIndex
	b.prevWriterIndex = 0

	// A reader mark never exceeds the reader, so only a reader past the
	// rolled back writer needs clamping.
	if b.readerIndex > b.writerIndex {
		b.readerIndex = b.writerIndex
		if ^b.prevReaderIndex > b.writerIndex {
			b.prevReaderIndex = ^b.writerIndex
		}
	}
	return b
}

// Reset clears all indices (reader, writer, and marks) while keeping the
// backing array. Cap() is unchanged. Use Close to release the backing array.
func (b *DefaultByteBuf) Reset() (result ByteBuf) {
	b.readerIndex = 0
	b.writerIndex = 0
	b.prevReaderIndex = 0
	b.prevWriterIndex = 0
	return b
}

func (b *DefaultByteBuf) Bytes() []byte {
	// Returns a mutable view of the readable region.
	// Mutating the returned slice will mutate the internal buffer directly.
	return b.buf[b.readerIndex:b.writerIndex]
}

func (b *DefaultByteBuf) BytesCopy() []byte {
	// Returns a copy of the readable region. Modifying the returned slice will not affect the internal buffer.
	if b.readerIndex == b.writerIndex {
		return []byte{}
	}
	cp := make([]byte, b.writerIndex-b.readerIndex)
	copy(cp, b.buf[b.readerIndex:b.writerIndex])
	return cp
}

// Compact moves the readable region to the beginning of the buffer and adjusts indices (including marked indices).
func (b *DefaultByteBuf) Compact() ByteBuf {
	if b.readerIndex == 0 {
		return b
	}
	readable := b.ReadableBytes()
	if readable > 0 {
		copy(b.buf[0:], b.buf[b.readerIndex:b.writerIndex])
	}
	shift := b.readerIndex
	b.readerIndex = 0
	b.writerIndex = readable
	if b.prevReaderIndex < 0 {
		b.prevReaderIndex = ^max(^b.prevReaderIndex-shift, 0)
	}
	if b.prevWriterIndex > 0 {
		if b.prevWriterIndex >= shift {
			b.prevWriterIndex -= shift
		} else {
			b.prevWriterIndex = 0
		}
	}
	return b
}

// EnsureCapacity guarantees that at least n bytes of writable space are
// available. Compaction and growth keep data from a reader mark, so the
// reader index can remain nonzero afterwards.
func (b *DefaultByteBuf) EnsureCapacity(n int) (result ByteBuf) {
	if n < 0 {
		panic(ErrInsufficientSize)
	}
	if n <= b.Cap()-b.writerIndex {
		return b
	}
	kept := b.writerIndex - b._PreservedStart()
	if n <= b.Cap()-kept {
		b._Rebase(b.buf)
		return b
	}
	b._GrowTo(b._CapacityFor(kept + n))
	return b
}

func (b *DefaultByteBuf) ReadableBytes() int {
	return b.writerIndex - b.readerIndex
}

func (b *DefaultByteBuf) Cap() int {
	return len(b.buf)
}

func (b *DefaultByteBuf) Grow(v int) (result ByteBuf) {
	if v > 0 {
		if v > math.MaxInt-b.Cap() {
			panic(ErrInsufficientSize)
		}
		b._GrowTo(b.Cap() + v)
	}
	return b
}

// Skip advances readerIndex by v bytes using only index arithmetic. Panics
// on a negative v or when v exceeds ReadableBytes.
func (b *DefaultByteBuf) Skip(v int) ByteBuf {
	if v < 0 {
		panic(ErrInsufficientSize)
	}
	if v == 0 {
		return b
	}
	if b.ReadableBytes() < v {
		panic(ErrInsufficientSize)
	}
	b.readerIndex += v
	return b
}

func (b *DefaultByteBuf) Clone() ByteBuf {
	// Optimize: directly copy readable data without creating intermediate slice
	readable := b.ReadableBytes()
	if readable == 0 {
		return EmptyByteBuf()
	}

	clone := newDefaultByteBuf()
	clone.buf = make([]byte, readable)
	copy(clone.buf, b.buf[b.readerIndex:b.writerIndex])
	clone.writerIndex = readable
	return clone
}

// AppendByte appends a single byte and returns the ByteBuf for chaining.
func (b *DefaultByteBuf) AppendByte(c byte) (result ByteBuf) {
	b._Prepare(1)
	b.buf[b.writerIndex] = c
	b.writerIndex++
	return b
}

// WriteByte implements io.ByteWriter interface with error return
func (b *DefaultByteBuf) WriteByte(c byte) (err error) {
	b._Prepare(1)
	b.buf[b.writerIndex] = c
	b.writerIndex++
	return nil // ByteBuf operations are designed to not fail for memory allocation
}

func (b *DefaultByteBuf) WriteBytes(bs []byte) (result ByteBuf) {
	pl := len(bs)
	b._Prepare(pl)
	copy(b.buf[b.writerIndex:], bs)
	b.writerIndex += pl
	return b
}

func (b *DefaultByteBuf) WriteByteBuf(buf ByteBuf) (result ByteBuf) {
	if buf == nil {
		panic(ErrNilObject)
	}

	// Reject before Bytes, which consolidates a composite source.
	if buf.ReadableBytes() > math.MaxInt-b.writerIndex {
		panic(ErrInsufficientSize)
	}
	b.WriteBytes(buf.Bytes())
	return b
}

// writeReaderChunk is the minimum space reserved for an unsized reader.
const writeReaderChunk = 4 * 1024

// _MaxEmptyReads bounds consecutive (0, nil) reads, matching bufio.
const _MaxEmptyReads = 100

func (b *DefaultByteBuf) WriteReader(reader io.Reader) (result ByteBuf) {
	if reader == nil {
		panic(ErrNilObject)
	}
	b._WriteReader(reader, math.MaxInt-b.writerIndex, false)
	return b
}

// _WriteReader reads reader until EOF and panics before exceeding limit bytes.
// checked reports that the caller already compared the length of a ByteBuf
// reader with limit.
func (b *DefaultByteBuf) _WriteReader(reader io.Reader, limit int, checked bool) {
	// These readers have an exact length and fill a read in one call, which
	// copies correctly even from memory that b's room shares. Avoid growing
	// the destination just to discover EOF after an exact fit.
	remaining := -1
	switch r := reader.(type) {
	case *bytes.Buffer:
		remaining = r.Len()
	case *bytes.Reader:
		remaining = r.Len()
	case *strings.Reader:
		remaining = r.Len()
	case *DefaultByteBuf:
		remaining = r.ReadableBytes()
	case *defaultCompositeByteBuf:
		remaining = r.ReadableBytes()
	case ByteBuf:
		// Another implementation, such as a wrapper, may read in pieces, so it
		// is read like any reader once its length is known to fit.
		if !checked && r.ReadableBytes() > limit {
			panic(ErrInsufficientSize)
		}
	}
	if remaining > limit {
		panic(ErrInsufficientSize)
	}

	// Publish what was read only when done, even on panic, so a reader over
	// b itself never sees bytes this call appends.
	pending := 0
	defer func() { b.writerIndex += pending }()
	empty := 0
	for remaining != 0 {
		// Reserve the known length, or 4 KiB for an unknown one even when
		// limit is smaller or zero, so a shared array detaches as before. The
		// read itself still stops at limit.
		start := b.writerIndex + pending
		reserve := remaining
		if remaining < 0 {
			reserve = min(writeReaderChunk, math.MaxInt-start)
		}

		// Growth must keep the pending bytes, so count them only there. It
		// may move the indices, so start is taken again.
		if reserve > len(b.buf)-start {
			b.writerIndex = start
			b._GrowTo(b._CapacityFor(start + reserve))
			b.writerIndex -= pending
			start = b.writerIndex + pending
		}
		var n int
		var err error
		if limit == 0 {
			// Without room, only a confirmed extra byte is an overflow.
			var probe [1]byte
			n, err = reader.Read(probe[:])
			if n != 0 {
				panic(ErrInsufficientSize)
			}
		} else {
			dst := b.buf[start:]
			dst = dst[:min(len(dst), limit)]
			n, err = reader.Read(dst)
			if n < 0 || n > len(dst) {
				panic(ErrInsufficientSize)
			}
			pending += n
			limit -= n
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			panic(err)
		}
		if n > 0 {
			empty = 0
			if remaining > 0 {
				remaining -= n
			}
			continue
		}

		// (0, nil) is not EOF, so retry a bounded number of times.
		empty++
		if empty == _MaxEmptyReads {
			panic(io.ErrNoProgress)
		}
	}
}

func (b *DefaultByteBuf) WriteString(s string) (result ByteBuf) {
	sl := len(s)
	if sl == 0 {
		return b
	}
	b._Prepare(sl)
	copy(b.buf[b.writerIndex:], s)
	b.writerIndex += sl
	return b
}

func (b *DefaultByteBuf) WriteInt16(v int16) ByteBuf {
	b.WriteUInt16(uint16(v))
	return b
}

func (b *DefaultByteBuf) WriteInt32(v int32) ByteBuf {
	b.WriteUInt32(uint32(v))
	return b
}

func (b *DefaultByteBuf) WriteInt64(v int64) ByteBuf {
	b.WriteUInt64(uint64(v))
	return b
}

func (b *DefaultByteBuf) WriteUInt16(v uint16) (result ByteBuf) {
	b._Prepare(2)
	binary.BigEndian.PutUint16(b.buf[b.writerIndex:], v)
	b.writerIndex += 2
	return b
}

func (b *DefaultByteBuf) WriteUInt32(v uint32) (result ByteBuf) {
	b._Prepare(4)
	binary.BigEndian.PutUint32(b.buf[b.writerIndex:], v)
	b.writerIndex += 4
	return b
}

func (b *DefaultByteBuf) WriteUInt64(v uint64) (result ByteBuf) {
	b._Prepare(8)
	binary.BigEndian.PutUint64(b.buf[b.writerIndex:], v)
	b.writerIndex += 8
	return b
}

func (b *DefaultByteBuf) WriteFloat32(v float32) (result ByteBuf) {
	b._Prepare(4)
	binary.BigEndian.PutUint32(b.buf[b.writerIndex:], math.Float32bits(v))
	b.writerIndex += 4
	return b
}

func (b *DefaultByteBuf) WriteFloat64(v float64) (result ByteBuf) {
	b._Prepare(8)
	binary.BigEndian.PutUint64(b.buf[b.writerIndex:], math.Float64bits(v))
	b.writerIndex += 8
	return b
}

func (b *DefaultByteBuf) WriteInt16LE(v int16) ByteBuf {
	b.WriteUInt16LE(uint16(v))
	return b
}

func (b *DefaultByteBuf) WriteInt32LE(v int32) ByteBuf {
	b.WriteUInt32LE(uint32(v))
	return b
}

func (b *DefaultByteBuf) WriteInt64LE(v int64) ByteBuf {
	b.WriteUInt64LE(uint64(v))
	return b
}

func (b *DefaultByteBuf) WriteUInt16LE(v uint16) (result ByteBuf) {
	b._Prepare(2)
	binary.LittleEndian.PutUint16(b.buf[b.writerIndex:], v)
	b.writerIndex += 2
	return b
}

func (b *DefaultByteBuf) WriteUInt32LE(v uint32) (result ByteBuf) {
	b._Prepare(4)
	binary.LittleEndian.PutUint32(b.buf[b.writerIndex:], v)
	b.writerIndex += 4
	return b
}

func (b *DefaultByteBuf) WriteUInt64LE(v uint64) (result ByteBuf) {
	b._Prepare(8)
	binary.LittleEndian.PutUint64(b.buf[b.writerIndex:], v)
	b.writerIndex += 8
	return b
}

func (b *DefaultByteBuf) WriteFloat32LE(v float32) (result ByteBuf) {
	b._Prepare(4)
	binary.LittleEndian.PutUint32(b.buf[b.writerIndex:], math.Float32bits(v))
	b.writerIndex += 4
	return b
}

func (b *DefaultByteBuf) WriteFloat64LE(v float64) (result ByteBuf) {
	b._Prepare(8)
	binary.LittleEndian.PutUint64(b.buf[b.writerIndex:], math.Float64bits(v))
	b.writerIndex += 8
	return b
}

// MustReadByte reads a single byte and panics if insufficient data (original ReadByte behavior)
func (b *DefaultByteBuf) MustReadByte() byte {
	if b.readerIndex == b.writerIndex {
		panic(ErrInsufficientSize)
	}

	b.readerIndex++
	return b.buf[b.readerIndex-1]
}

// ReadByte implements io.ByteReader interface with error return
func (b *DefaultByteBuf) ReadByte() (byte, error) {
	if b.readerIndex == b.writerIndex {
		return 0, ErrInsufficientSize
	}

	b.readerIndex++
	return b.buf[b.readerIndex-1], nil
}

func (b *DefaultByteBuf) ReadBytes(len int) []byte {
	if len < 0 {
		panic(ErrInsufficientSize)
	}
	if len == 0 {
		return []byte{}
	}

	if b.ReadableBytes() < len {
		panic(ErrInsufficientSize)
	}

	b.readerIndex += len
	return b.buf[b.readerIndex-len : b.readerIndex]
}

func (b *DefaultByteBuf) ReadByteBuf(len int) ByteBuf {
	buf := newDefaultByteBuf()
	buf.WriteBytes(b.ReadBytes(len))
	return buf
}

func (b *DefaultByteBuf) ReadWriter(writer io.Writer) (result ByteBuf) {
	bs := b.Bytes()
	n, err := writer.Write(bs)
	b.Skip(n)
	if err != nil {
		panic(err)
	}
	if n != len(bs) {
		panic(io.ErrShortWrite)
	}
	return b
}

func (b *DefaultByteBuf) ReadInt16() int16 {
	return int16(b.ReadUInt16())
}

func (b *DefaultByteBuf) ReadInt32() int32 {
	return int32(b.ReadUInt32())
}

func (b *DefaultByteBuf) ReadInt64() int64 {
	return int64(b.ReadUInt64())
}

func (b *DefaultByteBuf) ReadUInt16() uint16 {
	// Optimized: direct memory access without creating temporary slice
	if b.ReadableBytes() < 2 {
		panic(ErrInsufficientSize)
	}
	result := binary.BigEndian.Uint16(b.buf[b.readerIndex:])
	b.readerIndex += 2
	return result
}

func (b *DefaultByteBuf) ReadUInt32() uint32 {
	// Optimized: direct memory access without creating temporary slice
	if b.ReadableBytes() < 4 {
		panic(ErrInsufficientSize)
	}
	result := binary.BigEndian.Uint32(b.buf[b.readerIndex:])
	b.readerIndex += 4
	return result
}

func (b *DefaultByteBuf) ReadUInt64() uint64 {
	// Optimized: direct memory access without creating temporary slice
	if b.ReadableBytes() < 8 {
		panic(ErrInsufficientSize)
	}
	result := binary.BigEndian.Uint64(b.buf[b.readerIndex:])
	b.readerIndex += 8
	return result
}

func (b *DefaultByteBuf) ReadFloat32() float32 {
	// Optimized: direct memory access without creating temporary slice
	if b.ReadableBytes() < 4 {
		panic(ErrInsufficientSize)
	}
	result := math.Float32frombits(binary.BigEndian.Uint32(b.buf[b.readerIndex:]))
	b.readerIndex += 4
	return result
}

func (b *DefaultByteBuf) ReadFloat64() float64 {
	// Optimized: direct memory access without creating temporary slice
	if b.ReadableBytes() < 8 {
		panic(ErrInsufficientSize)
	}
	result := math.Float64frombits(binary.BigEndian.Uint64(b.buf[b.readerIndex:]))
	b.readerIndex += 8
	return result
}

func (b *DefaultByteBuf) ReadInt16LE() int16 {
	return int16(b.ReadUInt16LE())
}

func (b *DefaultByteBuf) ReadInt32LE() int32 {
	return int32(b.ReadUInt32LE())
}

func (b *DefaultByteBuf) ReadInt64LE() int64 {
	return int64(b.ReadUInt64LE())
}

func (b *DefaultByteBuf) ReadUInt16LE() uint16 {
	// Optimized: direct memory access without creating temporary slice
	if b.ReadableBytes() < 2 {
		panic(ErrInsufficientSize)
	}
	result := binary.LittleEndian.Uint16(b.buf[b.readerIndex:])
	b.readerIndex += 2
	return result
}

func (b *DefaultByteBuf) ReadUInt32LE() uint32 {
	// Optimized: direct memory access without creating temporary slice
	if b.ReadableBytes() < 4 {
		panic(ErrInsufficientSize)
	}
	result := binary.LittleEndian.Uint32(b.buf[b.readerIndex:])
	b.readerIndex += 4
	return result
}

func (b *DefaultByteBuf) ReadUInt64LE() uint64 {
	// Optimized: direct memory access without creating temporary slice
	if b.ReadableBytes() < 8 {
		panic(ErrInsufficientSize)
	}
	result := binary.LittleEndian.Uint64(b.buf[b.readerIndex:])
	b.readerIndex += 8
	return result
}

func (b *DefaultByteBuf) ReadFloat32LE() float32 {
	// Optimized: direct memory access without creating temporary slice
	if b.ReadableBytes() < 4 {
		panic(ErrInsufficientSize)
	}
	result := math.Float32frombits(binary.LittleEndian.Uint32(b.buf[b.readerIndex:]))
	b.readerIndex += 4
	return result
}

func (b *DefaultByteBuf) ReadFloat64LE() float64 {
	// Optimized: direct memory access without creating temporary slice
	if b.ReadableBytes() < 8 {
		panic(ErrInsufficientSize)
	}
	result := math.Float64frombits(binary.LittleEndian.Uint64(b.buf[b.readerIndex:]))
	b.readerIndex += 8
	return result
}

// _CapacityFor preserves the doubling policy, including non-power-of-two views.
func (b *DefaultByteBuf) _CapacityFor(required int) (size int) {
	if required < 0 {
		panic(ErrInsufficientSize)
	}
	size = b.Cap()
	if size == 0 {
		size = 32
	}
	for size < required {
		if size > math.MaxInt/2 {
			return required
		}
		size *= 2
	}
	return size
}

func (b *DefaultByteBuf) _Prepare(n int) {
	if n > b.Cap()-b.writerIndex {
		b._GrowTo(b._CapacityFor(b.writerIndex + n))
	}
}

func (b *DefaultByteBuf) _PreservedStart() (start int) {
	if b.prevReaderIndex < 0 {
		return ^b.prevReaderIndex
	}
	return b.readerIndex
}

func (b *DefaultByteBuf) _GrowTo(newCap int) {
	b._Rebase(make([]byte, newCap))
}

// _Rebase moves the data from the reader mark, or the reader when unmarked,
// to the start of next and shifts the indices. next may be b.buf itself.
func (b *DefaultByteBuf) _Rebase(next []byte) {
	offset := b._PreservedStart()
	copy(next, b.buf[offset:b.writerIndex])
	b.readerIndex -= offset
	b.writerIndex -= offset
	b.prevReaderIndex = max(b.prevReaderIndex, ^0)
	b.prevWriterIndex = max(0, b.prevWriterIndex-offset)
	b.buf = next
}

// Slice returns a view that shares the backing array with b. The view
// starts at the given offset within b's readable region and covers length
// bytes. Mutations through the view within its capacity are visible to b.
// A write that needs to grow beyond the initial capacity allocates a fresh
// backing array inside the view and detaches it from b.
func (b *DefaultByteBuf) Slice(from, length int) (result ByteBuf) {
	if from < 0 || length < 0 || from > b.ReadableBytes()-length {
		panic(ErrInsufficientSize)
	}
	start := b.readerIndex + from
	s := newDefaultByteBuf()
	s.buf = b.buf[start : start+length]
	s.writerIndex = length
	return s
}

// Duplicate returns a ByteBuf that shares b's backing array but keeps its
// own reader, writer, and mark indices. Writes that fit within the shared
// capacity are visible to b; writes that grow detach the duplicate.
func (b *DefaultByteBuf) Duplicate() ByteBuf {
	d := newDefaultByteBuf()
	d.buf = b.buf
	d.readerIndex = b.readerIndex
	d.writerIndex = b.writerIndex
	return d
}

// ReadSlice advances readerIndex by n and returns a zero-copy view over the
// consumed bytes. The returned view shares b's backing array.
func (b *DefaultByteBuf) ReadSlice(n int) ByteBuf {
	if n < 0 {
		panic(ErrInsufficientSize)
	}
	if b.ReadableBytes() < n {
		panic(ErrInsufficientSize)
	}
	start := b.readerIndex
	b.readerIndex += n
	s := newDefaultByteBuf()
	s.buf = b.buf[start : start+n]
	s.writerIndex = n
	return s
}

// Retain increments the reference count and returns the buffer for chaining.
func (b *DefaultByteBuf) Retain() ByteBuf {
	b.refcnt.Add(1)
	return b
}

// Release decrements the reference count. It returns true when the counter
// reaches zero, at which point the caller owns the final drop. Panics on
// underflow.
func (b *DefaultByteBuf) Release() bool {
	n := b.refcnt.Add(-1)
	if n < 0 {
		panic(ErrRefCountUnderflow)
	}
	return n == 0
}

// RefCnt returns the current reference count.
func (b *DefaultByteBuf) RefCnt() int32 {
	return b.refcnt.Load()
}
