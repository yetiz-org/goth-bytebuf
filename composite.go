package buf

import (
	"encoding/binary"
	"errors"
	"io"
	"math"
	"net"
	"slices"
	"sort"
	"sync/atomic"
	"unsafe"
)

// ErrCompositeOutOfRange is raised when a composite read or slice request
// exceeds the available readable region.
var ErrCompositeOutOfRange = errors.New("composite byte buf: out of range")

// CompositeByteBuf is a zero-copy ByteBuf that composes a sequence of
// component byte slices. Reads walk the components without copying; writes
// land in an internal writable tail so earlier components stay untouched.
// Components alias their sources, so mutations through the source (within
// the original capacity) remain visible through the composite. WriteTo and
// ReadWriter write one component at a time, so their writer must not write
// into memory that a later component shares.
//
// CompositeByteBuf is NOT goroutine-safe.
type CompositeByteBuf interface {
	ByteBuf
	Slicer
	RefCounted
	io.WriterTo

	// AddComponent appends a component that aliases the readable region of
	// bb. The composite does not Retain bb; the caller keeps ownership of
	// bb's lifecycle. Mutations to bb's readable region (within its
	// original capacity) remain visible through the composite. If adding bb
	// panics, c keeps the components, capacity, indices and marks it had
	// before, even when bb's methods changed them; bytes written over its
	// content and reference count changes stay.
	AddComponent(bb ByteBuf) CompositeByteBuf

	// AddComponents is the variadic form of AddComponent. If adding any of
	// bbs panics, none of them stays added, and c is restored as for
	// AddComponent.
	AddComponents(bbs ...ByteBuf) CompositeByteBuf
}

type compositeComponent struct {
	data      []byte
	endOffset int // cumulative length up to and including this component
}

// _AddState is the part of a composite that adding components may change,
// including indices that code outside this package can move from Bytes. The
// tail's reader index and marks stay zero, so its buffer and writer index
// cover it.
type _AddState struct {
	_Parts      []compositeComponent
	_Tail       *DefaultByteBuf
	_TailBuf    []byte
	_TailWriter int
	_Reader     int
	_Writer     int
	_PrevReader int
	_PrevWriter int
}

type defaultCompositeByteBuf struct {
	components    []compositeComponent
	tail          *DefaultByteBuf // when non-nil, last component aliases tail.Bytes()
	readerIdx     int
	writerIdx     int
	prevReaderIdx int
	prevWriterIdx int
	lastHit       int
	refcnt        atomic.Int32
	_Pinned       bool // a pending restore needs the slots of components
}

// Compile-time assertions guarding the ByteBuf / Slicer / RefCounted /
// CompositeByteBuf / io.WriterTo contracts.
var (
	_ ByteBuf          = (*defaultCompositeByteBuf)(nil)
	_ Slicer           = (*defaultCompositeByteBuf)(nil)
	_ RefCounted       = (*defaultCompositeByteBuf)(nil)
	_ CompositeByteBuf = (*defaultCompositeByteBuf)(nil)
	_ io.WriterTo      = (*defaultCompositeByteBuf)(nil)
)

// NewCompositeByteBuf creates an empty composite with refcount 1 and
// appends the provided components.
func NewCompositeByteBuf(bbs ...ByteBuf) (result CompositeByteBuf) {
	c := &defaultCompositeByteBuf{}
	c.refcnt.Store(1)
	switch len(bbs) {
	case 0:
		return c
	case 1:
		return c.AddComponent(bbs[0])
	}
	return c.AddComponents(bbs...)
}

// AddComponent appends bb's readable region as a new component. When bb is
// itself a CompositeByteBuf, the underlying components are flattened in so
// nested composites do not accumulate.
func (c *defaultCompositeByteBuf) AddComponent(bb ByteBuf) (result CompositeByteBuf) {
	if bb == nil {
		panic(ErrNilObject)
	}
	switch b := bb.(type) {
	case *defaultCompositeByteBuf:
		c._AppendFlattened(b)
	case *DefaultByteBuf:
		c._AppendBytes(b.Bytes())
	default:
		c._External(bb, true)
	}
	return c
}

// _AppendBytes appends bs as a component that aliases it.
func (c *defaultCompositeByteBuf) _AppendBytes(bs []byte) {
	if len(bs) == 0 {
		return
	}
	c._CheckRoom(len(bs))
	c._SealTail()
	end := c.writerIdx + len(bs)
	c.components = append(c.components, compositeComponent{data: bs, endOffset: end})
	c.writerIdx = end
}

// _External checks that the readable bytes of bb, a ByteBuf implemented
// outside this package, fit after c, and appends them as a component when add
// is set. Its methods may change c through a wrapper of c, for example by
// compacting, growing or writing it, so c is restored if this panics, as
// AddComponents does.
func (c *defaultCompositeByteBuf) _External(bb ByteBuf, add bool) {
	// Plain locals keep the save cheap; the state is built only to restore.
	parts, tail, pinned := c.components, c.tail, c._Pinned
	reader, writer, prevReader, prevWriter := c.readerIdx, c.writerIdx, c.prevReaderIdx, c.prevWriterIdx
	var tailBuf []byte
	tailWriter := 0
	if tail != nil {
		tailBuf, tailWriter = tail.buf, tail.writerIndex
	}

	// Only bb calls back into c, so only its calls need the saved slots kept.
	c._Pinned = true
	done := false
	defer func() {
		if !done {
			c._Restore(&_AddState{parts, tail, tailBuf, tailWriter, reader, writer, prevReader, prevWriter})
		}
		c._Pinned = pinned
	}()

	// Reject before Bytes, which may consolidate a composite that bb wraps.
	c._CheckRoom(bb.ReadableBytes())
	if add {
		c._AppendBytes(bb.Bytes())
	}
	done = true
}

// _Restore puts back the state saved before adding components panicked.
// Appends may have filled the spare capacity of the saved parts, and the tail
// may have been sealed, grown, written or trimmed together with the last part
// that views it. Without a tail, and in other slots, parts change only after
// _Unpin has copied them.
func (c *defaultCompositeByteBuf) _Restore(state *_AddState) {
	parts := state._Parts
	clear(parts[len(parts):cap(parts)])

	// A tail is the last component, which views its written bytes.
	if state._Tail != nil {
		state._Tail.buf, state._Tail.writerIndex = state._TailBuf, state._TailWriter
		parts[len(parts)-1] = compositeComponent{data: state._TailBuf[:state._TailWriter], endOffset: state._Writer}
	}
	c.components, c.tail, c.lastHit = parts, state._Tail, 0
	c.readerIdx, c.writerIdx = state._Reader, state._Writer
	c.prevReaderIdx, c.prevWriterIdx = state._PrevReader, state._PrevWriter
}

// _Unpin copies the component slots before they change in place while a
// pending restore still needs them.
func (c *defaultCompositeByteBuf) _Unpin() {
	if c._Pinned {
		c.components = slices.Clone(c.components)
		c._Pinned = false
	}
}

// AddComponents applies AddComponent to each provided ByteBuf in order. When
// one of them panics, the components added before it are removed again.
func (c *defaultCompositeByteBuf) AddComponents(bbs ...ByteBuf) (result CompositeByteBuf) {
	// A single AddComponent already leaves c unchanged when it panics.
	switch len(bbs) {
	case 0:
		return c
	case 1:
		return c.AddComponent(bbs[0])
	}

	// Save before reserving, so a failed batch also gives the growth back.
	parts, tail := c.components, c.tail
	reader, writer, prevReader, prevWriter := c.readerIdx, c.writerIdx, c.prevReaderIdx, c.prevWriterIdx
	if len(bbs) > cap(c.components)-len(c.components) {
		// Exclude empty buffers without calling user implementations twice.
		count := len(bbs)
		for _, bb := range bbs {
			switch b := bb.(type) {
			case *DefaultByteBuf:
				if b != nil && b.ReadableBytes() == 0 {
					count--
				}
			case *defaultCompositeByteBuf:
				if b != nil && b.ReadableBytes() == 0 {
					count--
				}
			}
		}
		if count == 0 {
			return c
		}
		c.components = slices.Grow(c.components, count)
	}

	// An earlier element can change the tail from its methods and still succeed.
	var tailBuf []byte
	tailWriter := 0
	if tail != nil {
		tailBuf, tailWriter = tail.buf, tail.writerIndex
	}

	// Restore without recover, so every panic, including panic(nil), propagates.
	done := false
	defer func() {
		if !done {
			c._Restore(&_AddState{parts, tail, tailBuf, tailWriter, reader, writer, prevReader, prevWriter})
		}
	}()
	for _, bb := range bbs {
		c.AddComponent(bb)
	}
	done = true
	return c
}

// _AppendFlattened copies sub's readable component slices (not the bytes
// themselves) into c.
func (c *defaultCompositeByteBuf) _AppendFlattened(sub *defaultCompositeByteBuf) {
	readable := sub.ReadableBytes()
	if readable == 0 {
		return
	}
	c._CheckRoom(readable)
	c._SealTail()
	startComp, startOff := sub._Locate(sub.readerIdx)
	first := sub.components[startComp].data[startOff:]
	if len(first) >= readable {
		first = first[:readable]
		end := c.writerIdx + len(first)
		c.components = append(c.components, compositeComponent{data: first, endOffset: end})
		c.writerIdx = end
		return
	}
	acc := c.writerIdx + len(first)
	c.components = append(c.components, compositeComponent{data: first, endOffset: acc})
	remain := readable - len(first)
	for i := startComp + 1; i < len(sub.components) && remain > 0; i++ {
		d := sub.components[i].data
		if len(d) >= remain {
			d = d[:remain]
			remain = 0
		} else {
			remain -= len(d)
		}
		acc += len(d)
		c.components = append(c.components, compositeComponent{data: d, endOffset: acc})
	}
	c.writerIdx = acc
}

// _Locate checks the current and next component for sequential access.
// Non-local jumps search the cumulative offsets instead of walking every segment.
func (c *defaultCompositeByteBuf) _Locate(pos int) (compIdx, offsetIn int) {
	if pos < 0 || pos >= c.writerIdx {
		panic(ErrCompositeOutOfRange)
	}
	i := c.lastHit
	if pos >= c.components[i].endOffset {
		i++
	}
	part := &c.components[i]
	start := part.endOffset - len(part.data)
	if pos < start || pos >= part.endOffset {
		i = sort.Search(len(c.components), func(j int) bool { return c.components[j].endOffset > pos })
		start = c.components[i].endOffset - len(c.components[i].data)
	}
	c.lastHit = i
	return i, pos - start
}

// ---------- index / state management ----------

func (c *defaultCompositeByteBuf) ReaderIndex() int { return c.readerIdx }
func (c *defaultCompositeByteBuf) WriterIndex() int { return c.writerIdx }
func (c *defaultCompositeByteBuf) ReadableBytes() int {
	return c.writerIdx - c.readerIdx
}

// Cap reports the total storage capacity: the sum of all component lengths
// plus the spare capacity in the writable tail, limited to math.MaxInt.
func (c *defaultCompositeByteBuf) Cap() (total int) {
	total = c.writerIdx
	if c.tail != nil {
		total += min(c.tail.Cap()-c.tail.writerIndex, math.MaxInt-c.writerIdx)
	}
	return total
}

func (c *defaultCompositeByteBuf) MarkReaderIndex() ByteBuf {
	c.prevReaderIdx = c.readerIdx
	return c
}

func (c *defaultCompositeByteBuf) ResetReaderIndex() ByteBuf {
	c.readerIdx = c.prevReaderIdx
	c.prevReaderIdx = 0
	return c
}

func (c *defaultCompositeByteBuf) MarkWriterIndex() ByteBuf {
	c.prevWriterIdx = c.writerIdx
	return c
}

// ResetWriterIndex rolls the writer back to the marked index. When the mark
// lies in the writable tail, later writes that fit its existing capacity
// reuse the discarded storage there, as with DefaultByteBuf, so views of the
// discarded bytes can observe them. A rollback across components drops the
// tail and keeps the views intact.
func (c *defaultCompositeByteBuf) ResetWriterIndex() (result ByteBuf) {
	end := c.prevWriterIdx
	c.prevWriterIdx = 0
	if end == c.writerIdx {
		return c
	}

	// Rewind both the component list and its writable backing storage.
	if c.tail != nil && end >= c.writerIdx-c.tail.writerIndex {
		c.tail.writerIndex -= c.writerIdx - end
		last := &c.components[len(c.components)-1]
		last.data = last.data[:c.tail.writerIndex]
		last.endOffset = end
	} else {
		c._Unpin()
		c.tail = nil
		keep := 0
		if end > 0 {
			i, off := c._Locate(end - 1)
			keep = i + 1
			c.components[i].data = c.components[i].data[:off+1]
			c.components[i].endOffset = end
		}
		c.components = slices.Delete(c.components, keep, len(c.components))
	}
	c.writerIdx = end
	c.readerIdx = min(c.readerIdx, end)
	c.prevReaderIdx = min(c.prevReaderIdx, end)
	c.lastHit = 0
	return c
}

// Reset drops all components and clears the indices and marks.
func (c *defaultCompositeByteBuf) Reset() ByteBuf {
	c.readerIdx = 0
	c.writerIdx = 0
	c.prevReaderIdx = 0
	c.prevWriterIdx = 0
	c.lastHit = 0
	c.components = nil
	c.tail = nil
	return c
}

// Close drops every component and the writable tail, and zeroes all
// indices. RefCnt is unaffected; refcount management is via Retain/Release.
func (c *defaultCompositeByteBuf) Close() error {
	c.components = nil
	c.tail = nil
	c.readerIdx = 0
	c.writerIdx = 0
	c.prevReaderIdx = 0
	c.prevWriterIdx = 0
	c.lastHit = 0
	return nil
}

func (c *defaultCompositeByteBuf) Skip(v int) ByteBuf {
	if v < 0 {
		panic(ErrInsufficientSize)
	}
	if v == 0 {
		return c
	}
	if c.ReadableBytes() < v {
		panic(ErrInsufficientSize)
	}
	c.readerIdx += v
	return c
}

// ---------- zero-copy query ----------

// Bytes returns a mutable view of the readable region. When the region
// spans multiple components, those components are consolidated into one
// first so the returned slice honors the mutable-view contract on
// subsequent calls as well.
func (c *defaultCompositeByteBuf) Bytes() (result []byte) {
	readable := c.ReadableBytes()
	if readable == 0 {
		return []byte{}
	}
	startComp, startOff := c._Locate(c.readerIdx)
	remainInFirst := len(c.components[startComp].data) - startOff
	if remainInFirst >= readable {
		return c.components[startComp].data[startOff : startOff+readable]
	}

	// Lazy consolidate from startComp onwards into a single component.
	merged := make([]byte, readable)
	copied := copy(merged, c.components[startComp].data[startOff:])
	for i := startComp + 1; copied < readable; i++ {
		copied += copy(merged[copied:], c.components[i].data)
	}
	newComponents := make([]compositeComponent, 0, startComp+2)
	newComponents = append(newComponents, c.components[:startComp]...)
	if startOff > 0 {
		// Keep a placeholder so offsets align: the trimmed prefix of the
		// old startComp still needs to account for the already-consumed
		// bytes ahead of readerIdx.
		newComponents = append(newComponents, compositeComponent{
			data:      c.components[startComp].data[:startOff],
			endOffset: c.readerIdx,
		})
	}
	newComponents = append(newComponents, compositeComponent{
		data:      merged,
		endOffset: c.readerIdx + readable,
	})
	c.components = newComponents
	c.tail = nil
	c.lastHit = 0
	return merged
}

// BytesCopy returns an independent copy of the readable region and does
// not mutate internal state.
func (c *defaultCompositeByteBuf) BytesCopy() (result []byte) {
	readable := c.ReadableBytes()
	if readable == 0 {
		return []byte{}
	}
	out := make([]byte, readable)
	startComp, startOff := c._Locate(c.readerIdx)
	copied := copy(out, c.components[startComp].data[startOff:])
	for i := startComp + 1; copied < readable; i++ {
		copied += copy(out[copied:], c.components[i].data)
	}
	return out
}

// Compact drops components whose bytes are fully consumed and trims the
// front of the first partially-consumed component. The readable region is
// preserved; readerIdx resets to 0 and marked indices shift accordingly.
func (c *defaultCompositeByteBuf) Compact() (result ByteBuf) {
	if c.readerIdx == 0 {
		return c
	}
	if c.readerIdx >= c.writerIdx {
		return c.Reset()
	}
	shift := c.readerIdx
	compIdx, offsetIn := c._Locate(shift)
	c._Unpin()
	c.components = slices.Delete(c.components, 0, compIdx)
	if offsetIn > 0 {
		c.components[0].data = c.components[0].data[offsetIn:]

		// Trim the writable tail too, without moving bytes shared by views.
		if len(c.components) == 1 && c.tail != nil {
			c.tail.buf = c.tail.buf[offsetIn:]
			c.tail.writerIndex -= offsetIn
		}
	}
	for i := range c.components {
		c.components[i].endOffset -= shift
	}
	c.writerIdx -= shift
	c.readerIdx = 0
	c.prevReaderIdx = max(0, c.prevReaderIdx-shift)
	c.prevWriterIdx = max(0, c.prevWriterIdx-shift)
	c.lastHit = 0
	return c
}

// Clone returns an independent DefaultByteBuf holding a flattened copy of
// the readable region. Callers can mutate the clone without affecting the
// composite or its sources.
func (c *defaultCompositeByteBuf) Clone() ByteBuf {
	readable := c.ReadableBytes()
	if readable == 0 {
		return EmptyByteBuf()
	}
	clone := newDefaultByteBuf()
	clone.buf = c.BytesCopy()
	clone.writerIndex = readable
	return clone
}

// Grow increases the writable capacity by v bytes. It ensures the internal
// tail has at least v additional bytes of spare capacity.
func (c *defaultCompositeByteBuf) Grow(v int) (result ByteBuf) {
	if v <= 0 {
		return c
	}

	// Existing spare counts too, so compare with the reported capacity.
	if v > math.MaxInt-c.Cap() {
		panic(ErrInsufficientSize)
	}
	c.ensureTail()
	c.tail.Grow(v)
	c.syncTailAfterWrite(0)
	return c
}

// EnsureCapacity guarantees at least n bytes of writable space. Write
// throughput benefits when the caller sizes the tail up front.
func (c *defaultCompositeByteBuf) EnsureCapacity(n int) (result ByteBuf) {
	if n < 0 {
		panic(ErrInsufficientSize)
	}
	if n == 0 {
		return c
	}
	c._CheckRoom(n)
	spare := 0
	if c.tail != nil {
		spare = c.tail.Cap() - c.tail.writerIndex
	}
	if spare >= n {
		return c
	}
	c.ensureTail()
	c.tail.EnsureCapacity(n)
	c.syncTailAfterWrite(0)
	return c
}

// ---------- writable tail machinery ----------

// _CheckRoom rejects n more bytes when the absolute offsets would overflow int.
func (c *defaultCompositeByteBuf) _CheckRoom(n int) {
	if n > math.MaxInt-c.writerIdx {
		panic(ErrInsufficientSize)
	}
}

// _SealTail stops appending to the current tail before another component is
// added. An empty tail component is dropped so it cannot pin unused storage.
func (c *defaultCompositeByteBuf) _SealTail() {
	if c.tail == nil {
		return
	}
	if last := len(c.components) - 1; len(c.components[last].data) == 0 {
		c.components[last] = compositeComponent{}
		c.components = c.components[:last]
	}
	c.tail = nil
}

// ensureTail prepares a writable tail component. If the current tail is
// sealed (nil), a fresh *DefaultByteBuf is attached as the last component.
func (c *defaultCompositeByteBuf) ensureTail() {
	if c.tail != nil {
		return
	}
	c.tail = newDefaultByteBuf()
	c.components = append(c.components, compositeComponent{
		data:      nil,
		endOffset: c.writerIdx,
	})
}

// syncTailAfterWrite re-aliases the last component's data against the
// current tail.Bytes() view and advances the composite writerIdx by delta.
// Must be called after every tail mutation because DefaultByteBuf._Prepare
// may have reallocated the backing array.
func (c *defaultCompositeByteBuf) syncTailAfterWrite(delta int) {
	last := len(c.components) - 1
	c.components[last].data = c.tail.buf[:c.tail.writerIndex]
	c.components[last].endOffset += delta
	c.writerIdx += delta
}

// _TailWrite executes fn, which writes n bytes, on the tail, re-aliases the
// last component, and advances writerIdx by the number of bytes fn wrote.
func (c *defaultCompositeByteBuf) _TailWrite(n int, fn func(t *DefaultByteBuf)) {
	c._CheckRoom(n)
	c.ensureTail()
	before := c.tail.writerIndex
	fn(c.tail)
	c.syncTailAfterWrite(c.tail.writerIndex - before)
}

// ---------- Write / io.Writer / io.WriterAt ----------

func (c *defaultCompositeByteBuf) Write(p []byte) (n int, err error) {
	if len(p) == 0 {
		return 0, nil
	}
	c._TailWrite(len(p), func(t *DefaultByteBuf) {
		_, _ = t.Write(p)
	})
	return len(p), nil
}

// WriteAt writes p at the absolute offset. Writes into the range already
// covered by existing components alias those components' backing arrays;
// writes past writerIdx extend the writable tail.
func (c *defaultCompositeByteBuf) WriteAt(p []byte, offset int64) (n int, err error) {
	pl := len(p)
	if pl == 0 {
		return 0, nil
	}
	if offset < 0 || offset > int64(math.MaxInt-pl) {
		panic(ErrInsufficientSize)
	}
	off := int(offset)

	// The tail owns gap filling and can reserve the full range in one grow.
	if off >= c.writerIdx {
		c.ensureTail()
		before := c.tail.writerIndex
		n, err = c.tail.WriteAt(p, int64(before+(off-c.writerIdx)))
		c.syncTailAfterWrite(c.tail.writerIndex - before)
		return n, err
	}

	// Overlap with existing components: write through their backing arrays.
	written := 0
	for pos := off; written < pl && pos < c.writerIdx; pos = off + written {
		compIdx, offIn := c._Locate(pos)
		dst := c.components[compIdx].data[offIn:]

		// A split write must not read source bytes that an earlier copy replaced.
		if written == 0 && pl > len(dst) {
			p = slices.Clone(p)
		}
		written += copy(dst, p[written:])
	}

	// Tail of p beyond writerIdx: extend.
	if written < pl {
		remain := p[written:]
		c._TailWrite(len(remain), func(t *DefaultByteBuf) {
			_, _ = t.Write(remain)
		})
	}
	return pl, nil
}

func (c *defaultCompositeByteBuf) AppendByte(b byte) (result ByteBuf) {
	c._TailWrite(1, func(t *DefaultByteBuf) { t.AppendByte(b) })
	return c
}

func (c *defaultCompositeByteBuf) WriteByte(b byte) (err error) {
	c._TailWrite(1, func(t *DefaultByteBuf) { _ = t.WriteByte(b) })
	return nil
}

func (c *defaultCompositeByteBuf) WriteBytes(bs []byte) (result ByteBuf) {
	if len(bs) == 0 {
		return c
	}
	c._TailWrite(len(bs), func(t *DefaultByteBuf) { t.WriteBytes(bs) })
	return c
}

func (c *defaultCompositeByteBuf) WriteString(s string) (result ByteBuf) {
	if len(s) == 0 {
		return c
	}
	c._TailWrite(len(s), func(t *DefaultByteBuf) { t.WriteString(s) })
	return c
}

func (c *defaultCompositeByteBuf) WriteByteBuf(buf ByteBuf) (result ByteBuf) {
	if buf == nil {
		panic(ErrNilObject)
	}

	// Reject before Bytes, which consolidates a composite source.
	c._CheckRoom(buf.ReadableBytes())
	c.WriteBytes(buf.Bytes())
	return c
}

func (c *defaultCompositeByteBuf) WriteReader(reader io.Reader) (result ByteBuf) {
	if reader == nil {
		panic(ErrNilObject)
	}

	// Check another implementation before the tail exists, since its methods
	// may change c; c is restored if its length does not fit.
	checked := false
	switch r := reader.(type) {
	case *DefaultByteBuf, *defaultCompositeByteBuf:
	case ByteBuf:
		c._External(r, false)
		checked = true
	}
	c.ensureTail()
	tail := c.tail
	before := tail.writerIndex

	// A reader can deliver bytes before failing. Publish them even on panic.
	defer func() {
		n := tail.writerIndex - before
		if c.tail == tail {
			c.syncTailAfterWrite(n)
			return
		}

		// The reader restructured c, for example through Bytes, so keep the
		// delivered bytes as their own component.
		if n > 0 {
			c._SealTail()
			end := c.writerIdx + n
			c.components = append(c.components, compositeComponent{data: tail.buf[before:tail.writerIndex], endOffset: end})
			c.writerIdx = end
		}
	}()
	tail._WriteReader(reader, math.MaxInt-c.writerIdx, checked)
	return c
}

func (c *defaultCompositeByteBuf) WriteInt16(v int16) ByteBuf   { c.WriteUInt16(uint16(v)); return c }
func (c *defaultCompositeByteBuf) WriteInt32(v int32) ByteBuf   { c.WriteUInt32(uint32(v)); return c }
func (c *defaultCompositeByteBuf) WriteInt64(v int64) ByteBuf   { c.WriteUInt64(uint64(v)); return c }
func (c *defaultCompositeByteBuf) WriteInt16LE(v int16) ByteBuf { c.WriteUInt16LE(uint16(v)); return c }
func (c *defaultCompositeByteBuf) WriteInt32LE(v int32) ByteBuf { c.WriteUInt32LE(uint32(v)); return c }
func (c *defaultCompositeByteBuf) WriteInt64LE(v int64) ByteBuf { c.WriteUInt64LE(uint64(v)); return c }

func (c *defaultCompositeByteBuf) WriteUInt16(v uint16) ByteBuf {
	var b [2]byte
	binary.BigEndian.PutUint16(b[:], v)
	return c.WriteBytes(b[:])
}

func (c *defaultCompositeByteBuf) WriteUInt32(v uint32) ByteBuf {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], v)
	return c.WriteBytes(b[:])
}

func (c *defaultCompositeByteBuf) WriteUInt64(v uint64) ByteBuf {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], v)
	return c.WriteBytes(b[:])
}

func (c *defaultCompositeByteBuf) WriteFloat32(v float32) ByteBuf {
	return c.WriteUInt32(math.Float32bits(v))
}

func (c *defaultCompositeByteBuf) WriteFloat64(v float64) ByteBuf {
	return c.WriteUInt64(math.Float64bits(v))
}

func (c *defaultCompositeByteBuf) WriteUInt16LE(v uint16) ByteBuf {
	var b [2]byte
	binary.LittleEndian.PutUint16(b[:], v)
	return c.WriteBytes(b[:])
}

func (c *defaultCompositeByteBuf) WriteUInt32LE(v uint32) ByteBuf {
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], v)
	return c.WriteBytes(b[:])
}

func (c *defaultCompositeByteBuf) WriteUInt64LE(v uint64) ByteBuf {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], v)
	return c.WriteBytes(b[:])
}

func (c *defaultCompositeByteBuf) WriteFloat32LE(v float32) ByteBuf {
	return c.WriteUInt32LE(math.Float32bits(v))
}

func (c *defaultCompositeByteBuf) WriteFloat64LE(v float64) ByteBuf {
	return c.WriteUInt64LE(math.Float64bits(v))
}

// ---------- Read / io.Reader ----------

func (c *defaultCompositeByteBuf) Read(p []byte) (n int, err error) {
	if c.ReadableBytes() == 0 {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	toCopy := c.ReadableBytes()
	if toCopy > len(p) {
		toCopy = len(p)
	}
	startComp, startOff := c._Locate(c.readerIdx)
	first := c.components[startComp].data[startOff:]
	if len(first) >= toCopy {
		// copy handles overlap within one segment.
		copy(p, first[:toCopy])
		c.readerIdx += toCopy
		return toCopy, nil
	}

	// Copying the earlier segments overwrites a later one that shares memory
	// with the part of p they fill, for example when p is the room of a
	// shared buffer. Stage the copy then. Comparing addresses follows
	// crypto/internal/alias.
	dst := p[:toCopy]
	staged := false
	lo := uintptr(unsafe.Pointer(unsafe.SliceData(dst)))
	end := lo + uintptr(len(first))
	left := toCopy - len(first)
	for _, comp := range c.components[startComp+1:] {
		if left <= 0 {
			break
		}
		size := min(len(comp.data), left)
		start := uintptr(unsafe.Pointer(unsafe.SliceData(comp.data)))
		if start < end && lo < start+uintptr(size) {
			staged = true
			break
		}
		end += uintptr(size)
		left -= size
	}
	if staged {
		dst = make([]byte, toCopy)
	}
	copied := copy(dst, first)
	for i := startComp + 1; copied < toCopy; i++ {
		copied += copy(dst[copied:], c.components[i].data)
	}
	if staged {
		copy(p, dst)
	}
	c.readerIdx += toCopy
	return toCopy, nil
}

func (c *defaultCompositeByteBuf) MustReadByte() byte {
	b, err := c.ReadByte()
	if err != nil {
		panic(ErrInsufficientSize)
	}
	return b
}

func (c *defaultCompositeByteBuf) ReadByte() (value byte, err error) {
	if c.readerIdx >= c.writerIdx {
		return 0, ErrInsufficientSize
	}
	compIdx, off := c._Locate(c.readerIdx)
	c.readerIdx++
	return c.components[compIdx].data[off], nil
}

func (c *defaultCompositeByteBuf) ReadBytes(n int) (result []byte) {
	if n < 0 {
		panic(ErrInsufficientSize)
	}
	if n == 0 {
		return []byte{}
	}
	if c.ReadableBytes() < n {
		panic(ErrInsufficientSize)
	}
	startComp, startOff := c._Locate(c.readerIdx)
	remain := c.components[startComp].data[startOff:]
	if len(remain) >= n {
		c.readerIdx += n
		return remain[:n]
	}
	out := make([]byte, n)
	copied := copy(out, remain)
	for i := startComp + 1; copied < n; i++ {
		copied += copy(out[copied:], c.components[i].data)
	}
	c.readerIdx += n
	return out
}

func (c *defaultCompositeByteBuf) ReadByteBuf(n int) (result ByteBuf) {
	if n < 0 || n > c.ReadableBytes() {
		panic(ErrInsufficientSize)
	}
	buf := newDefaultByteBuf()
	if n > 0 {
		buf._Prepare(n)
		c._ReadMultiByte(buf.buf, n)
		buf.writerIndex = n
	}
	return buf
}

func (c *defaultCompositeByteBuf) ReadWriter(writer io.Writer) (result ByteBuf) {
	if c.ReadableBytes() > 0 {
		i, off := c._Locate(c.readerIdx)
		if _, err := c._Drain(writer, i, off); err != nil {
			panic(err)
		}
	}
	return c
}

// _ReadMultiByte fetches n bytes into dst[:n], advancing the reader.
func (c *defaultCompositeByteBuf) _ReadMultiByte(dst []byte, n int) {
	if c.ReadableBytes() < n {
		panic(ErrInsufficientSize)
	}
	startComp, startOff := c._Locate(c.readerIdx)
	first := c.components[startComp].data[startOff:]
	if len(first) >= n {
		copy(dst[:n], first[:n])
		c.readerIdx += n
		return
	}
	copied := copy(dst[:n], first)
	for i := startComp + 1; copied < n; i++ {
		copied += copy(dst[copied:n], c.components[i].data)
	}
	c.readerIdx += n
}

func (c *defaultCompositeByteBuf) ReadUInt16() (value uint16) {
	var tmp [2]byte
	c._ReadMultiByte(tmp[:], 2)
	return binary.BigEndian.Uint16(tmp[:])
}

func (c *defaultCompositeByteBuf) ReadUInt32() (value uint32) {
	var tmp [4]byte
	c._ReadMultiByte(tmp[:], 4)
	return binary.BigEndian.Uint32(tmp[:])
}

func (c *defaultCompositeByteBuf) ReadUInt64() (value uint64) {
	var tmp [8]byte
	c._ReadMultiByte(tmp[:], 8)
	return binary.BigEndian.Uint64(tmp[:])
}

func (c *defaultCompositeByteBuf) ReadInt16() int16 { return int16(c.ReadUInt16()) }
func (c *defaultCompositeByteBuf) ReadInt32() int32 { return int32(c.ReadUInt32()) }
func (c *defaultCompositeByteBuf) ReadInt64() int64 { return int64(c.ReadUInt64()) }

func (c *defaultCompositeByteBuf) ReadFloat32() float32 {
	return math.Float32frombits(c.ReadUInt32())
}
func (c *defaultCompositeByteBuf) ReadFloat64() float64 {
	return math.Float64frombits(c.ReadUInt64())
}

func (c *defaultCompositeByteBuf) ReadUInt16LE() (value uint16) {
	var tmp [2]byte
	c._ReadMultiByte(tmp[:], 2)
	return binary.LittleEndian.Uint16(tmp[:])
}

func (c *defaultCompositeByteBuf) ReadUInt32LE() (value uint32) {
	var tmp [4]byte
	c._ReadMultiByte(tmp[:], 4)
	return binary.LittleEndian.Uint32(tmp[:])
}

func (c *defaultCompositeByteBuf) ReadUInt64LE() (value uint64) {
	var tmp [8]byte
	c._ReadMultiByte(tmp[:], 8)
	return binary.LittleEndian.Uint64(tmp[:])
}

func (c *defaultCompositeByteBuf) ReadInt16LE() int16 { return int16(c.ReadUInt16LE()) }
func (c *defaultCompositeByteBuf) ReadInt32LE() int32 { return int32(c.ReadUInt32LE()) }
func (c *defaultCompositeByteBuf) ReadInt64LE() int64 { return int64(c.ReadUInt64LE()) }
func (c *defaultCompositeByteBuf) ReadFloat32LE() float32 {
	return math.Float32frombits(c.ReadUInt32LE())
}
func (c *defaultCompositeByteBuf) ReadFloat64LE() float64 {
	return math.Float64frombits(c.ReadUInt64LE())
}

// ---------- Slicer ----------

// Slice returns a sub-composite view over [from, from+length) within the
// readable region. The view shares component storage with the parent and
// is itself a ByteBuf.
func (c *defaultCompositeByteBuf) Slice(from, length int) (result ByteBuf) {
	if from < 0 || length < 0 || from > c.ReadableBytes()-length {
		panic(ErrInsufficientSize)
	}
	sub := &defaultCompositeByteBuf{}
	sub.refcnt.Store(1)
	if length == 0 {
		return sub
	}
	startAbs := c.readerIdx + from
	endAbs := startAbs + length
	startComp, startOffIn := c._Locate(startAbs)
	endComp, endOffInIncl := c._Locate(endAbs - 1)
	if startComp == endComp {
		data := c.components[startComp].data[startOffIn : endOffInIncl+1]
		sub.components = []compositeComponent{{data: data, endOffset: length}}
		sub.writerIdx = length
		return sub
	}
	sub.components = make([]compositeComponent, 0, endComp-startComp+1)
	acc := 0
	firstData := c.components[startComp].data[startOffIn:]
	acc += len(firstData)
	sub.components = append(sub.components, compositeComponent{data: firstData, endOffset: acc})
	for i := startComp + 1; i < endComp; i++ {
		d := c.components[i].data
		acc += len(d)
		sub.components = append(sub.components, compositeComponent{data: d, endOffset: acc})
	}
	lastData := c.components[endComp].data[:endOffInIncl+1]
	acc += len(lastData)
	sub.components = append(sub.components, compositeComponent{data: lastData, endOffset: acc})
	sub.writerIdx = acc
	return sub
}

// Duplicate returns an independent view that shares components with c but
// has its own reader/writer and mark indices.
func (c *defaultCompositeByteBuf) Duplicate() (result ByteBuf) {
	sub := &defaultCompositeByteBuf{}
	sub.refcnt.Store(1)
	parts := c.components

	// An empty tail shares no bytes; copying it would pin its reserved storage.
	if last := len(parts) - 1; last >= 0 && len(parts[last].data) == 0 {
		parts = parts[:last]
	}
	sub.components = append([]compositeComponent(nil), parts...)
	sub.readerIdx = c.readerIdx
	sub.writerIdx = c.writerIdx
	return sub
}

// ReadSlice advances readerIdx by n and returns a sub-composite covering
// the consumed bytes.
func (c *defaultCompositeByteBuf) ReadSlice(n int) ByteBuf {
	if n < 0 {
		panic(ErrInsufficientSize)
	}
	if c.ReadableBytes() < n {
		panic(ErrInsufficientSize)
	}
	view := c.Slice(0, n)
	c.readerIdx += n
	return view
}

// ---------- RefCounted ----------

func (c *defaultCompositeByteBuf) Retain() ByteBuf {
	c.refcnt.Add(1)
	return c
}

func (c *defaultCompositeByteBuf) Release() bool {
	n := c.refcnt.Add(-1)
	if n < 0 {
		panic(ErrRefCountUnderflow)
	}
	return n == 0
}

func (c *defaultCompositeByteBuf) RefCnt() int32 {
	return c.refcnt.Load()
}

// ---------- io.WriterTo ----------

// WriteTo drains the readable region. TCP and Unix sockets can batch
// multiple components via net.Buffers without copying their contents.
func (c *defaultCompositeByteBuf) WriteTo(w io.Writer) (n int64, err error) {
	if c.ReadableBytes() == 0 {
		return 0, nil
	}
	i, off := c._Locate(c.readerIdx)
	switch w.(type) {
	case *net.TCPConn, *net.UnixConn:
		if i+1 < len(c.components) {
			bufs := make(net.Buffers, 0, len(c.components)-i)
			for _, part := range c.components[i:] {
				if len(part.data) > off {
					bufs = append(bufs, part.data[off:])
				}
				off = 0
			}
			n, err = bufs.WriteTo(w)
			c.readerIdx += int(n)
			return n, err
		}
	}
	return c._Drain(w, i, off)
}

func (c *defaultCompositeByteBuf) _Drain(w io.Writer, i, off int) (total int64, err error) {
	// The destination can append to this same tail while we drain.
	end := c.writerIdx
	for _, part := range c.components[i:] {
		if c.readerIdx >= end {
			break
		}
		seg := part.data[off:]
		off = 0
		seg = seg[:min(len(seg), end-c.readerIdx)]
		if len(seg) == 0 {
			continue
		}
		n, writeErr := w.Write(seg)
		if n < 0 || n > len(seg) {
			return total, io.ErrShortWrite
		}
		c.readerIdx += n
		total += int64(n)
		if writeErr != nil {
			return total, writeErr
		}
		if n < len(seg) {
			return total, io.ErrShortWrite
		}
	}
	return total, nil
}
