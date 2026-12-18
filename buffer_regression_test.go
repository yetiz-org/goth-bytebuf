package buf

import (
	"bytes"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"
)

func TestWriteAtAbsoluteGrowth(t *testing.T) {
	b := NewByteBufString("abc")
	b.Skip(1).MarkReaderIndex().Skip(1).MarkWriterIndex()
	end := b.Cap() + 1
	n, err := b.WriteAt([]byte("xy"), int64(end-2))
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.Equal(t, 2, b.ReaderIndex())
	require.Equal(t, end, b.WriterIndex())
	require.Equal(t, "xy", string(b.Bytes()[len(b.Bytes())-2:]))
	b.ResetReaderIndex().ResetWriterIndex()
	require.Equal(t, "bc", string(b.Bytes()))
}

func TestWriteAtReusedGap(t *testing.T) {
	b := NewByteBufString("abcdef")
	src := b.Bytes()[1:3]
	b.Reset()
	_, err := b.WriteAt(src, 4)
	require.NoError(t, err)
	require.Equal(t, []byte{0, 0, 0, 0, 'b', 'c'}, b.Bytes())
}

func TestCompositeResume(t *testing.T) {
	t.Run("compact tail", func(t *testing.T) {
		c := NewCompositeByteBuf(bb("ab"))
		c.WriteString("cde")
		view := c.Slice(3, 2)
		c.Skip(3).Compact().WriteString("f")
		require.Equal(t, "def", string(c.BytesCopy()))
		require.Equal(t, "de", string(view.Bytes()))
	})
	for _, seal := range []bool{false, true} {
		name := "rollback tail"
		if seal {
			name = "rollback across components"
		}
		t.Run(name, func(t *testing.T) {
			c := NewCompositeByteBuf()
			c.WriteString("abc").MarkWriterIndex().WriteString("de")
			if seal {
				c.AddComponent(bb("fg"))
				c.WriteString("hi")
			}
			c.ResetWriterIndex().WriteString("x")
			require.Equal(t, "abcx", string(c.BytesCopy()))
		})
	}
}

func TestCompositeReaderFailure(t *testing.T) {
	c := NewCompositeByteBuf(bb("a"))
	c.WriteString("b")
	r := io.MultiReader(strings.NewReader("cd"), iotest.ErrReader(io.ErrUnexpectedEOF))
	require.PanicsWithValue(t, io.ErrUnexpectedEOF, func() { c.WriteReader(iotest.DataErrReader(r)) })
	require.Equal(t, "abcd", string(c.BytesCopy()))
	c.WriteString("e")
	require.Equal(t, "abcde", string(c.BytesCopy()))
}

type _ShortSink struct{}

func (_ShortSink) Write(p []byte) (n int, err error) { return len(p) / 2, nil }

func TestShortDrain(t *testing.T) {
	c := NewCompositeByteBuf(bb("abc"), bb("de"))
	c.Skip(1)
	n, err := c.WriteTo(_ShortSink{})
	require.ErrorIs(t, err, io.ErrShortWrite)
	require.Equal(t, int64(1), n)
	require.Equal(t, "cde", string(c.BytesCopy()))
	for _, b := range []ByteBuf{NewByteBufString("ab"), NewCompositeByteBuf(bb("ab"), bb("cd"))} {
		want := b.BytesCopy()[1:]
		require.PanicsWithValue(t, io.ErrShortWrite, func() { b.ReadWriter(_ShortSink{}) })
		var w bytes.Buffer
		b.ReadWriter(&w)
		require.Equal(t, 0, b.ReadableBytes())
		require.Equal(t, want, w.Bytes())
	}
}

func TestReaderExactFit(t *testing.T) {
	b := EmptyByteBuf()
	b.WriteReader(bytes.NewReader(nil))
	require.Zero(t, b.Cap())
	b.EnsureCapacity(4096)
	size := b.Cap()
	data := strings.Repeat("a", size)
	for _, r := range []io.Reader{bytes.NewReader([]byte(data)), strings.NewReader(data), bytes.NewBufferString(data)} {
		b.Reset().WriteReader(r)
		require.Equal(t, size, b.Cap())
		require.Equal(t, data, string(b.Bytes()))
	}
}

func TestEnsureMarkedCapacity(t *testing.T) {
	b := NewByteBufString(strings.Repeat("x", 32))
	b.Skip(1).MarkReaderIndex().Skip(30).EnsureCapacity(60)
	require.GreaterOrEqual(t, b.Cap()-b.WriterIndex(), 60)
	b.ResetReaderIndex()
	require.Equal(t, 31, b.ReadableBytes())
}

func TestWriterRollbackAfterRead(t *testing.T) {
	for _, b := range []ByteBuf{EmptyByteBuf(), NewCompositeByteBuf()} {
		b.WriteString("ab").MarkWriterIndex().WriteString("cd")
		b.Skip(3).MarkReaderIndex().ResetWriterIndex()
		require.Zero(t, b.ReadableBytes())
		b.Grow(8).WriteString("ef").ResetReaderIndex()
		require.Equal(t, "ef", string(b.BytesCopy()))
	}
}

type _SizeSink struct{ _Sizes []int }

func (s *_SizeSink) Write(p []byte) (n int, err error) {
	s._Sizes = append(s._Sizes, len(p))
	if len(p) == 0 {
		return 0, io.ErrShortWrite
	}
	return len(p), nil
}

func TestCompositeSelfDrainExtraWrite(t *testing.T) {
	for _, drain := range []func(c CompositeByteBuf, w io.Writer) error{
		func(c CompositeByteBuf, w io.Writer) error { _, err := c.WriteTo(w); return err },
		func(c CompositeByteBuf, w io.Writer) error { c.ReadWriter(w); return nil },
	} {
		// The first write fills the empty reserved tail that the loop visits next.
		c := NewCompositeByteBuf(bb("ab"))
		c.EnsureCapacity(8)
		sink := &_SizeSink{}
		require.NoError(t, drain(c, io.MultiWriter(c, sink)))
		require.Equal(t, []int{2}, sink._Sizes)
		require.Equal(t, "ab", string(c.BytesCopy()))
	}
}

func TestCompositeSelfDrain(t *testing.T) {
	c := NewCompositeByteBuf(bb("ab"))
	c.WriteString("cd")
	n, err := c.WriteTo(c)
	require.NoError(t, err)
	require.Equal(t, int64(4), n)
	require.Equal(t, "abcd", string(c.BytesCopy()))
}

func TestCompositeWriteAtOverlap(t *testing.T) {
	for _, tc := range []struct {
		_Name             string
		_From, _To, _Size int
		_Want             string
	}{
		{"right", 0, 1, 4, "aabcdf"},
		{"left", 1, 0, 4, "bcdeef"},
		{"extend", 0, 2, 6, "ababcdef"},
		{"single", 0, 1, 2, "aabdef"},
	} {
		t.Run(tc._Name, func(t *testing.T) {
			src := []byte("abcdef")
			c := NewCompositeByteBuf(NewSharedByteBuf(src[:3]), NewSharedByteBuf(src[3:]))
			n, err := c.WriteAt(src[tc._From:tc._From+tc._Size], int64(tc._To))
			require.NoError(t, err)
			require.Equal(t, tc._Size, n)
			require.Equal(t, tc._Want[:6], string(src))
			require.Equal(t, tc._Want, string(c.BytesCopy()))
			require.Zero(t, c.ReaderIndex())
			require.Equal(t, len(tc._Want), c.WriterIndex())
		})
	}
	t.Run("full components", func(t *testing.T) {
		for _, tc := range []struct {
			_Size int
			_Want string
		}{{4, "ababcdgh"}, {6, "ababcdef"}} {
			x := []byte("abcdefgh")
			c := NewCompositeByteBuf(NewSharedByteBuf(x[:4:4]), NewSharedByteBuf(x[4:]))
			_, err := c.WriteAt(x[:tc._Size], 2)
			require.NoError(t, err)
			require.Equal(t, tc._Want, string(x))
			require.Equal(t, tc._Want, string(c.BytesCopy()))
		}
	})
	t.Run("tail spill", func(t *testing.T) {
		c := NewCompositeByteBuf()
		c.WriteString("abcd")
		n, err := c.WriteAt(c.Bytes(), 2)
		require.NoError(t, err)
		require.Equal(t, 4, n)
		require.Equal(t, "ababcd", string(c.BytesCopy()))
	})
}

func TestSharedWriteBoundary(t *testing.T) {
	src := []byte("abcdefgh")
	b := NewSharedByteBuf(src[:2])
	_, err := b.WriteAt([]byte("X"), 1)
	require.NoError(t, err)
	b.AppendByte('Y')
	require.Equal(t, "aXY", string(b.Bytes()))
	require.Equal(t, "aXcdefgh", string(src))

	// Spare capacity beyond len stays owned by the caller.
	spare := append(make([]byte, 0, 8), "ab"...)
	b = NewSharedByteBuf(spare)
	_, err = b.WriteAt([]byte("c"), 2)
	require.NoError(t, err)
	require.Equal(t, "abc", string(b.Bytes()))
	require.Zero(t, spare[:3][2])

	// An unsized reader needs 4 KiB of room before it writes in place.
	for _, size := range []int{4095, 4096} {
		bs := make([]byte, size)
		NewSharedByteBuf(bs).Reset().WriteReader(iotest.OneByteReader(strings.NewReader("x")))
		require.Equal(t, size == 4096, bs[0] == 'x')
	}
}

// _EmbeddedComposite implements CompositeByteBuf only through embedding.
type _EmbeddedComposite struct{ CompositeByteBuf }

func TestCompositeSizeLimit(t *testing.T) {
	piece := bb("xyz")
	c := NewCompositeByteBuf(piece).(*defaultCompositeByteBuf)

	// Model consumed components that place piece at the last representable offsets.
	c.components[0].endOffset = math.MaxInt - 1
	c.readerIdx = math.MaxInt - 4
	c.writerIdx = math.MaxInt - 1
	sized := bytes.NewBufferString("ab")
	own := NewByteBufString("ab")
	parts := NewCompositeByteBuf(bb("a"), bb("b"))
	for _, op := range []func(){
		func() { c.AddComponent(piece) },
		func() { c.AddComponent(NewCompositeByteBuf(piece)) },
		func() { c.EnsureCapacity(2) },
		func() { c.Grow(2) },
		func() { c.WriteString("ab") },
		func() { c.WriteReader(strings.NewReader("ab")) },
		func() { c.WriteReader(sized) },
		func() { c.WriteReader(own) },
		func() { c.WriteReader(parts) },
		func() { c.WriteReader(_EmbeddedComposite{parts}) },
		func() { c.WriteReader(struct{ ByteBuf }{own}) },
		func() { c.WriteReader(c) },
	} {
		require.PanicsWithValue(t, ErrInsufficientSize, op)
		require.Equal(t, math.MaxInt-1, c.WriterIndex())
		require.Equal(t, math.MaxInt-4, c.ReaderIndex())
		require.Equal(t, "xyz", string(c.BytesCopy()))
	}
	require.Equal(t, 2, sized.Len())
	require.Equal(t, 2, own.ReadableBytes())
	require.Equal(t, 2, parts.ReadableBytes())

	// A known-length source that exactly fits is read whole.
	e := NewCompositeByteBuf(bb("xyz")).(*defaultCompositeByteBuf)
	e.components[0].endOffset = math.MaxInt - 2
	e.readerIdx = math.MaxInt - 5
	e.writerIdx = math.MaxInt - 2
	e.WriteReader(_EmbeddedComposite{parts})
	require.Equal(t, math.MaxInt, e.WriterIndex())
	require.Equal(t, "xyzab", string(e.BytesCopy()))
	require.Zero(t, parts.ReadableBytes())

	// Spare already reported in Cap leaves no room to grow.
	c.EnsureCapacity(1)
	require.Equal(t, math.MaxInt, c.Cap())
	require.PanicsWithValue(t, ErrInsufficientSize, func() { c.Grow(1) })

	// An unsized reader publishes what fits, then rejects the excess.
	require.PanicsWithValue(t, ErrInsufficientSize, func() { c.WriteReader(iotest.OneByteReader(strings.NewReader("ab"))) })
	require.Equal(t, math.MaxInt, c.WriterIndex())
	require.Equal(t, math.MaxInt, c.Cap())
	require.PanicsWithValue(t, ErrInsufficientSize, func() { c.AppendByte('c') })
	c.WriteReader(iotest.OneByteReader(strings.NewReader("")))
	require.Equal(t, "xyza", string(c.BytesCopy()))
}

func TestSliceBoundOverflow(t *testing.T) {
	for _, b := range []ByteBuf{NewByteBufString("ab"), NewCompositeByteBuf(bb("ab"))} {
		require.PanicsWithValue(t, ErrInsufficientSize, func() { b.(Slicer).Slice(1, math.MaxInt) })
	}
}

func TestCompositeSealEmptyTail(t *testing.T) {
	for name, add := range map[string]func(c CompositeByteBuf){
		"source": func(c CompositeByteBuf) { c.AddComponent(bb("x")) },
		"nested": func(c CompositeByteBuf) { c.AddComponent(NewCompositeByteBuf(bb("x"))) },
	} {
		t.Run(name, func(t *testing.T) {
			c := NewCompositeByteBuf()
			for round := range 4 {
				c.EnsureCapacity(1 << 20)
				switch round {
				case 1, 3:
					// Roll back a tail write so the reserved tail is empty again.
					c.MarkWriterIndex().WriteString("z").ResetWriterIndex()
				case 2:
					c = c.Duplicate().(CompositeByteBuf)
					c.EnsureCapacity(1 << 20)
				}
				add(c)
			}
			for _, part := range c.(*defaultCompositeByteBuf).components {
				require.NotEmpty(t, part.data)
				require.Less(t, cap(part.data), 1<<20)
			}
			view := c.Slice(1, 2)
			c.WriteString("y")
			require.Equal(t, "xxxxy", string(c.BytesCopy()))
			require.Equal(t, "xx", string(view.Bytes()))
		})
	}

	// An empty source does not seal the tail, so the reservation survives.
	c := NewCompositeByteBuf().EnsureCapacity(1 << 20)
	c.(CompositeByteBuf).AddComponent(bb(""))
	require.GreaterOrEqual(t, c.Cap()-c.WriterIndex(), 1<<20)
}

func TestCompositeRollbackReusesTail(t *testing.T) {
	c := NewCompositeByteBuf().EnsureCapacity(1 << 20).(CompositeByteBuf)
	for range 3 {
		c.WriteString("a").MarkWriterIndex().WriteString("b").ResetWriterIndex()
	}
	require.Equal(t, "aaa", string(c.BytesCopy()))
	require.Len(t, c.(*defaultCompositeByteBuf).components, 1)
	require.GreaterOrEqual(t, c.Cap(), 1<<20)

	// Discarded bytes are reused, as with DefaultByteBuf.
	for _, b := range []ByteBuf{EmptyByteBuf(), NewCompositeByteBuf()} {
		b.WriteString("abc").MarkWriterIndex().WriteString("de")
		view := b.(Slicer).Slice(3, 2)
		b.ResetWriterIndex().WriteString("x")
		require.Equal(t, "abcx", string(b.BytesCopy()))
		require.Equal(t, "xe", string(view.BytesCopy()))
	}
}

type _ReaderFunc func(p []byte) (n int, err error)

func (f _ReaderFunc) Read(p []byte) (n int, err error) { return f(p) }

func TestWriteReaderEmptyReads(t *testing.T) {
	for _, b := range []ByteBuf{EmptyByteBuf(), NewCompositeByteBuf()} {
		src := strings.NewReader("abc")
		stalls := 1
		b.WriteReader(_ReaderFunc(func(p []byte) (n int, err error) {
			if stalls > 0 {
				stalls--
				return 0, nil
			}
			return src.Read(p)
		}))
		require.Equal(t, "abc", string(b.BytesCopy()))

		calls := 0
		require.PanicsWithValue(t, io.ErrNoProgress, func() {
			b.WriteReader(_ReaderFunc(func(p []byte) (n int, err error) {
				calls++
				return 0, nil
			}))
		})
		require.Equal(t, 100, calls)
		require.Equal(t, "abc", string(b.BytesCopy()))
	}
}

func TestSocketWriteTo(t *testing.T) {
	dir, err := os.MkdirTemp("", "bb")
	require.NoError(t, err)
	defer os.RemoveAll(dir)
	for _, network := range []string{"tcp", "unix"} {
		t.Run(network, func(t *testing.T) {
			addr := "127.0.0.1:0"
			if network == "unix" {
				addr = filepath.Join(dir, "s")
			}
			l, err := net.Listen(network, addr)
			require.NoError(t, err)
			defer l.Close()
			client, err := net.Dial(network, l.Addr().String())
			require.NoError(t, err)
			defer client.Close()
			server, err := l.Accept()
			require.NoError(t, err)
			defer server.Close()
			deadline := time.Now().Add(5 * time.Second)
			require.NoError(t, client.SetDeadline(deadline))
			require.NoError(t, server.SetDeadline(deadline))
			received := make(chan []byte, 1)
			go func() {
				data, err := io.ReadAll(server)
				if err != nil {
					data = nil
				}
				received <- data
			}()

			// More segments than one writev call accepts, starting inside the first.
			c := NewCompositeByteBuf()
			var want []byte
			for i := range 2049 {
				part := []byte{byte(i), byte(i >> 8)}
				c.AddComponent(NewSharedByteBuf(part))
				want = append(want, part...)
			}
			c.Skip(1)
			n, err := c.WriteTo(client)
			require.NoError(t, err)
			require.Equal(t, int64(len(want)-1), n)
			require.Zero(t, c.ReadableBytes())
			require.NoError(t, client.Close())
			require.Equal(t, want[1:], <-received)
		})
	}
}

func TestMarkSurvivesGrowth(t *testing.T) {
	// A mark at index 0, set directly or moved there by growth, is still a mark.
	b := NewByteBufString("abc")
	b.MarkReaderIndex().Skip(2).EnsureCapacity(64)
	require.Equal(t, "abc", string(b.ResetReaderIndex().Bytes()))

	b = NewByteBufString("abc")
	b.Skip(1).MarkReaderIndex().Skip(1).EnsureCapacity(64).Grow(256)
	require.Equal(t, "c", string(b.Bytes()))
	require.Equal(t, "bc", string(b.ResetReaderIndex().Bytes()))

	// Compaction inside EnsureCapacity keeps the marked bytes as well.
	b = NewByteBufString(strings.Repeat("x", 30))
	b.Skip(10).MarkReaderIndex().Skip(10).EnsureCapacity(10)
	require.Equal(t, 32, b.Cap())
	require.Equal(t, strings.Repeat("x", 20), string(b.ResetReaderIndex().Bytes()))
}

func TestWriteReaderFromByteBuf(t *testing.T) {
	for _, wrap := range []func(b ByteBuf) io.Reader{
		func(b ByteBuf) io.Reader { return b },
		func(b ByteBuf) io.Reader { return io.LimitReader(b, 64) },
	} {
		for _, b := range []ByteBuf{NewByteBufString("ab"), NewCompositeByteBuf(bb("a"), bb("b"))} {
			// Reading itself, directly or wrapped, moves the readable bytes once.
			b.WriteReader(wrap(b))
			require.Equal(t, "ab", string(b.BytesCopy()))
			require.Equal(t, 2, b.ReaderIndex())
			require.Equal(t, 4, b.WriterIndex())
		}
	}
}

func TestWriteReaderReentrantBytes(t *testing.T) {
	c := NewCompositeByteBuf(bb("a"), bb("b"))
	c.MarkReaderIndex()
	calls := 0
	r := _ReaderFunc(func(p []byte) (n int, err error) {
		calls++
		_ = c.Bytes() // merges the components and drops the writable tail
		p[0] = 'Z'
		return 1, io.ErrUnexpectedEOF
	})
	require.PanicsWithValue(t, io.ErrUnexpectedEOF, func() { c.WriteReader(r) })
	require.Equal(t, 1, calls)
	require.Equal(t, "abZ", string(c.BytesCopy()))
	require.Equal(t, 3, c.WriterIndex())
	c.WriteString("x")
	require.Equal(t, "abZx", string(c.ResetReaderIndex().BytesCopy()))
}

func TestWriteByteBufLimit(t *testing.T) {
	src := NewCompositeByteBuf(bb("a"), bb("b"))
	b := &DefaultByteBuf{writerIndex: math.MaxInt - 1}
	require.PanicsWithValue(t, ErrInsufficientSize, func() { b.WriteByteBuf(src) })
	require.Len(t, src.(*defaultCompositeByteBuf).components, 2)
	require.Equal(t, math.MaxInt-1, b.WriterIndex())

	// Embedding keeps the known length, so the source is rejected unread.
	own := NewByteBufString("ab")
	for _, r := range []io.Reader{src, _EmbeddedComposite{src}, own, struct{ ByteBuf }{own}} {
		require.PanicsWithValue(t, ErrInsufficientSize, func() { b.WriteReader(r) })
		require.Equal(t, math.MaxInt-1, b.WriterIndex())
		require.Nil(t, b.buf)
	}
	require.Equal(t, 2, src.ReadableBytes())
	require.Equal(t, 2, own.ReadableBytes())
}

type _CountingBuf struct {
	ByteBuf
	_Calls *int
}

func (b _CountingBuf) Bytes() (bs []byte) {
	*b._Calls++
	return b.ByteBuf.Bytes()
}

type _NilPanicBuf struct{ ByteBuf }

func (_NilPanicBuf) Bytes() (bs []byte) { panic(nil) }

func TestCompositeBatchLimit(t *testing.T) {
	c := NewCompositeByteBuf(bb("xyz")).(*defaultCompositeByteBuf)
	c.components[0].endOffset = math.MaxInt - 4
	c.readerIdx = math.MaxInt - 7
	c.writerIdx = math.MaxInt - 4
	c.MarkReaderIndex().MarkWriterIndex()
	view := c.Slice(0, 3)
	calls := 0
	for _, tc := range []struct {
		_Batch []ByteBuf
		_Want  error
	}{
		{[]ByteBuf{bb("ab"), bb("cde")}, ErrInsufficientSize},
		{[]ByteBuf{bb("a"), nil}, ErrNilObject},
		{[]ByteBuf{bb("a"), NewCompositeByteBuf(bb("bc"), bb("de"))}, ErrInsufficientSize},
		{[]ByteBuf{bb("a"), c}, ErrInsufficientSize},

		// Once "a" is added, the wrapper of c reports 4 bytes and is rejected
		// before Bytes.
		{[]ByteBuf{bb("a"), _CountingBuf{c, &calls}}, ErrInsufficientSize},
		{[]ByteBuf{bb("a"), _NilPanicBuf{bb("b")}}, nil},
	} {
		if tc._Want != nil {
			require.PanicsWithValue(t, tc._Want, func() { c.AddComponents(tc._Batch...) })
		} else {
			require.Panics(t, func() { c.AddComponents(tc._Batch...) })
		}
		require.Equal(t, math.MaxInt-4, c.WriterIndex())
		require.Equal(t, math.MaxInt-7, c.ReaderIndex())
		require.Equal(t, math.MaxInt-7, c.prevReaderIdx)
		require.Equal(t, math.MaxInt-4, c.prevWriterIdx)
		require.Equal(t, "xyz", string(c.BytesCopy()))
		require.Equal(t, "xyz", string(view.BytesCopy()))
		require.Len(t, c.components, 1)
	}
	require.Zero(t, calls)
	c.AddComponents(bb("a"), bb("bcd"))
	require.Equal(t, math.MaxInt, c.WriterIndex())
	require.Equal(t, "xyzabcd", string(c.BytesCopy()))

	// Order, self references and single Bytes calls are kept.
	calls = 0
	d := NewCompositeByteBuf(bb("ab"))
	d.AddComponents(_CountingBuf{bb("c"), &calls}, d)
	require.Equal(t, "abcabc", string(d.BytesCopy()))
	require.Equal(t, 1, calls)
}

func TestWriteReaderAliasedComposite(t *testing.T) {
	// A composite source with a segment in the room of a shared destination.
	// Its known length fills that room in place whatever its size. A wrapper
	// has an unknown length, so it needs 4 KiB of room to start in place and
	// then detaches.
	for _, size := range []int{2, 4095, 4096, 4097} {
		for _, tc := range []struct {
			_Parts func(x []byte) []ByteBuf
			_Want  string
		}{
			{func(x []byte) []ByteBuf { return []ByteBuf{bb("X"), NewSharedByteBuf(x[:1])} }, "Xa"},
			{func(x []byte) []ByteBuf { return []ByteBuf{NewSharedByteBuf(x[:1]), bb("X")} }, "aX"},
			{func(x []byte) []ByteBuf { return []ByteBuf{NewSharedByteBuf(x[1:2]), NewSharedByteBuf(x[:1])} }, "ba"},
			{func(x []byte) []ByteBuf { return []ByteBuf{bb("X"), bb("a")} }, "Xa"},
		} {
			for _, embed := range []bool{false, true} {
				x := make([]byte, size)
				copy(x, "ab")
				src := NewCompositeByteBuf(tc._Parts(x)...)
				var reader io.Reader = src
				if embed {
					reader = _EmbeddedComposite{src}
				}
				dst := NewSharedByteBuf(x).Reset()
				dst.WriteReader(reader)
				require.Equal(t, tc._Want, string(dst.BytesCopy()))
				require.Zero(t, src.ReadableBytes())
				written := "ab"
				if !embed || size >= 4096 {
					written = tc._Want
				}
				require.Equal(t, written, string(x[:2]))

				// A later write stays in x only within len(x).
				dst.WriteString("!")
				require.Equal(t, tc._Want+"!", string(dst.BytesCopy()))
				require.Equal(t, !embed && size > 2, bytes.HasPrefix(x, []byte(tc._Want+"!")))
			}
		}
	}

	// Segments shifted by one byte on either side of the destination.
	raw := []byte("abcde")
	src := NewCompositeByteBuf(NewSharedByteBuf(raw[:2]), NewSharedByteBuf(raw[2:4]))
	dst := NewSharedByteBuf(raw[1:]).Reset()
	dst.WriteReader(src)
	require.Equal(t, "abcd", string(dst.Bytes()))
	require.Equal(t, "aabcd", string(raw))

	raw = []byte("abcde")
	src = NewCompositeByteBuf(NewSharedByteBuf(raw[1:3]), NewSharedByteBuf(raw[3:]))
	dst = NewSharedByteBuf(raw[:4]).Reset()
	dst.WriteReader(src)
	require.Equal(t, "bcde", string(dst.Bytes()))
	require.Equal(t, "bcdee", string(raw))

	// A known-length reader reads overlapping memory in one call.
	raw = make([]byte, 8192)
	copy(raw, "abcdef")
	dst = NewSharedByteBuf(raw[1:]).Reset()
	dst.WriteReader(bytes.NewReader(raw[:6]))
	require.Equal(t, "abcdef", string(dst.Bytes()))
	require.Equal(t, "aabcdef", string(raw[:7]))

	// A segment that only the part of p after it covers needs no staging.
	raw = bytes.Repeat([]byte("b"), 4096)
	src = NewCompositeByteBuf(NewByteBuf(bytes.Repeat([]byte("a"), 2048)), NewSharedByteBuf(raw[2048:]))
	src.MarkReaderIndex()
	var n int
	var err error
	allocs := testing.AllocsPerRun(10, func() {
		src.ResetReaderIndex()
		n, err = src.Read(raw)
	})
	require.Zero(t, allocs)
	require.Equal(t, 4096, n)
	require.NoError(t, err)
	require.Equal(t, strings.Repeat("a", 2048)+strings.Repeat("b", 2048), string(raw))
}

// _SizedBuf reports a fixed readable length regardless of its content.
type _SizedBuf struct {
	ByteBuf
	_Size int
}

func (b _SizedBuf) ReadableBytes() (n int) { return b._Size }

// _ShortBuf returns at most one byte per Read.
type _ShortBuf struct{ CompositeByteBuf }

func (b _ShortBuf) Read(p []byte) (n int, err error) {
	return b.CompositeByteBuf.Read(p[:min(len(p), 1)])
}

func TestWriteReaderExternalByteBuf(t *testing.T) {
	// Other implementations are read until EOF whatever length they report.
	for _, size := range []int{0, 1, 2, 5} {
		for _, dst := range []ByteBuf{EmptyByteBuf(), NewCompositeByteBuf(), NewSharedByteBuf(make([]byte, 8)).Reset()} {
			src := NewByteBufString("ab")
			dst.WriteReader(_SizedBuf{src, size})
			require.Equal(t, "ab", string(dst.BytesCopy()))
			require.Zero(t, src.ReadableBytes())
		}
	}

	// With less than 4 KiB of room, such a source is read into a fresh array,
	// so reading it in pieces cannot see its own earlier writes.
	x := []byte("ab")
	src := NewCompositeByteBuf(bb("X"), NewSharedByteBuf(x[:1]))
	dst := NewSharedByteBuf(x).Reset()
	dst.WriteReader(_ShortBuf{src})
	require.Equal(t, "Xa", string(dst.BytesCopy()))
	require.Equal(t, "ab", string(x))
	require.Zero(t, src.ReadableBytes())
}

// _PanicBytes panics in Bytes after calling the wrapped Bytes.
type _PanicBytes struct{ ByteBuf }

func (b _PanicBytes) Bytes() (bs []byte) {
	b.ByteBuf.Bytes()
	panic(io.ErrUnexpectedEOF)
}

// _BytesLength reports the length of the wrapped Bytes and panics in Bytes.
type _BytesLength struct{ ByteBuf }

func (b _BytesLength) ReadableBytes() (n int) { return len(b.ByteBuf.Bytes()) }

func (_BytesLength) Bytes() (bs []byte) { panic(io.ErrUnexpectedEOF) }

func TestAddComponentRestore(t *testing.T) {
	for _, add := range []func(c CompositeByteBuf, bb ByteBuf){
		func(c CompositeByteBuf, bb ByteBuf) { c.AddComponent(bb) },
		func(c CompositeByteBuf, bb ByteBuf) { c.AddComponents(bb) },
		func(c CompositeByteBuf, bb ByteBuf) { c.AddComponents(bb, bb) },
	} {
		// A wrapper of c consolidates c in Bytes or in ReadableBytes, then
		// panics.
		for _, wrap := range []func(c ByteBuf) ByteBuf{
			func(c ByteBuf) ByteBuf { return _PanicBytes{c} },
			func(c ByteBuf) ByteBuf { return _BytesLength{c} },
		} {
			own := []byte("xy")
			c := NewCompositeByteBuf(NewSharedByteBuf(own[:1]), NewSharedByteBuf(own[1:]))
			c.EnsureCapacity(32)
			capacity := c.Cap()
			require.PanicsWithValue(t, io.ErrUnexpectedEOF, func() { add(c, wrap(c)) })
			require.Equal(t, capacity, c.Cap())
			own[0] = 'X'
			require.Equal(t, "Xy", string(c.BytesCopy()))
			c.WriteString("z")
			require.Equal(t, "Xyz", string(c.BytesCopy()))
		}
	}
}

// _ReadingBytes marks and reads the wrapped composite in Bytes, then panics.
type _ReadingBytes struct{ CompositeByteBuf }

func (b _ReadingBytes) Bytes() (bs []byte) {
	b.CompositeByteBuf.MarkReaderIndex().MarkWriterIndex()
	b.CompositeByteBuf.ReadByte()
	panic(io.ErrUnexpectedEOF)
}

func TestAddComponentRestoresIndices(t *testing.T) {
	for _, add := range []func(c CompositeByteBuf){
		func(c CompositeByteBuf) { c.AddComponent(_ReadingBytes{c}) },
		func(c CompositeByteBuf) { c.AddComponents(_ReadingBytes{c}) },
		func(c CompositeByteBuf) { c.AddComponents(NewByteBufString("z"), _ReadingBytes{c}) },
	} {
		c := NewCompositeByteBuf(NewByteBufString("abc"))
		c.Skip(1).MarkReaderIndex().MarkWriterIndex().Skip(1)

		// Indices and marks the wrapper moved come back with the components.
		require.PanicsWithValue(t, io.ErrUnexpectedEOF, func() { add(c) })
		require.Equal(t, 2, c.ReaderIndex())
		require.Equal(t, 3, c.WriterIndex())
		require.Equal(t, "c", string(c.BytesCopy()))
		c.WriteString("d")
		require.Equal(t, "bcd", string(c.ResetReaderIndex().BytesCopy()))
		require.Equal(t, "bc", string(c.ResetWriterIndex().BytesCopy()))
	}
}

// _HookBuf runs _Do on the wrapped composite from ReadableBytes or from
// Bytes, then panics unless _Pass is set. Its content is "h".
type _HookBuf struct {
	CompositeByteBuf
	_InLength bool
	_Pass     bool
	_Do       func(c CompositeByteBuf)
}

func (b _HookBuf) ReadableBytes() (n int) {
	if b._InLength {
		b._Run()
	}
	return 1
}

func (b _HookBuf) Bytes() (bs []byte) {
	if !b._InLength {
		b._Run()
	}
	return []byte("h")
}

func (b _HookBuf) _Run() {
	b._Do(b.CompositeByteBuf)
	if !b._Pass {
		panic(io.ErrUnexpectedEOF)
	}
}

// _CompositeState describes the private state a failed add must restore,
// including which arrays the components, their slots and the tail use, but
// not the bytes in them.
func _CompositeState(c *defaultCompositeByteBuf) (state string) {
	var sb strings.Builder
	parts := c.components[:cap(c.components)]
	fmt.Fprintf(&sb, "parts %p len %d cap %d\n", unsafe.SliceData(parts), len(c.components), cap(parts))
	for i, part := range parts {
		fmt.Fprintf(&sb, "%d: %p len %d cap %d end %d\n", i, unsafe.SliceData(part.data), len(part.data), cap(part.data), part.endOffset)
	}
	if t := c.tail; t != nil {
		fmt.Fprintf(&sb, "tail %p buf %p len %d cap %d indices %d %d %d %d\n", t, unsafe.SliceData(t.buf), len(t.buf), cap(t.buf), t.readerIndex, t.writerIndex, t.prevReaderIndex, t.prevWriterIndex)
	}
	fmt.Fprintf(&sb, "indices %d %d %d %d cap %d pinned %v", c.readerIdx, c.writerIdx, c.prevReaderIdx, c.prevWriterIdx, c.Cap(), c._Pinned)
	return sb.String()
}

// _HookOp is a change that an external ByteBuf makes to the composite it wraps.
type _HookOp struct {
	_Name string
	_Do   func(c CompositeByteBuf)
}

// _HookOps lists every mutating call, then the pairs of those that change
// the structure.
func _HookOps() (ops []_HookOp) {
	failing := func(c CompositeByteBuf) {
		defer func() { recover() }()
		c.AddComponent(_HookBuf{CompositeByteBuf: c, _Do: func(c CompositeByteBuf) {
			c.Skip(min(c.ReadableBytes(), 1)).Compact().WriteString("f")
		}})
	}
	ops = []_HookOp{
		{"compact", func(c CompositeByteBuf) { c.Compact() }},
		{"grow", func(c CompositeByteBuf) { c.Grow(1) }},
		{"grow_big", func(c CompositeByteBuf) { c.Grow(64) }},
		{"ensure", func(c CompositeByteBuf) { c.EnsureCapacity(1) }},
		{"ensure_big", func(c CompositeByteBuf) { c.EnsureCapacity(100) }},
		{"write", func(c CompositeByteBuf) { c.WriteString("q") }},
		{"write_big", func(c CompositeByteBuf) { c.WriteString(strings.Repeat("q", 100)) }},
		{"write_at_end", func(c CompositeByteBuf) { c.WriteAt([]byte("q"), int64(c.WriterIndex())) }},
		{"write_at_gap", func(c CompositeByteBuf) { c.WriteAt([]byte("q"), int64(c.WriterIndex()+3)) }},
		{"write_reader", func(c CompositeByteBuf) { c.WriteReader(strings.NewReader("qq")) }},
		{"write_buf", func(c CompositeByteBuf) { c.WriteByteBuf(bb("q")) }},
		{"reset", func(c CompositeByteBuf) { c.Reset() }},
		{"close", func(c CompositeByteBuf) { c.Close() }},
		{"skip", func(c CompositeByteBuf) { c.Skip(min(c.ReadableBytes(), 1)) }},
		{"read", func(c CompositeByteBuf) { c.ReadByte() }},
		{"read_slice", func(c CompositeByteBuf) { c.ReadSlice(min(c.ReadableBytes(), 1)) }},
		{"mark", func(c CompositeByteBuf) { c.MarkReaderIndex().MarkWriterIndex() }},
		{"rollback", func(c CompositeByteBuf) { c.ResetWriterIndex() }},
		{"rewind", func(c CompositeByteBuf) { c.ResetReaderIndex() }},
		{"bytes", func(c CompositeByteBuf) { c.Bytes() }},
		{"add", func(c CompositeByteBuf) { c.AddComponent(bb("n")) }},
		{"adds", func(c CompositeByteBuf) { c.AddComponents(bb("n"), bb("m")) }},
		{"add_self", func(c CompositeByteBuf) { c.AddComponent(c) }},
		{"add_external", func(c CompositeByteBuf) { c.AddComponent(struct{ ByteBuf }{bb("e")}) }},
		{"add_failing", failing},
		{"retain", func(c CompositeByteBuf) { c.Retain().(CompositeByteBuf).Release() }},
		{"views", func(c CompositeByteBuf) { c.Duplicate(); c.Slice(0, c.ReadableBytes()) }},
	}
	paired := []string{"compact", "grow_big", "ensure_big", "write", "write_big", "write_at_gap", "write_reader", "reset", "skip", "mark", "rollback", "bytes", "add", "add_external", "add_failing"}
	byName := map[string]_HookOp{}
	for _, op := range ops {
		byName[op._Name] = op
	}
	for _, first := range paired {
		for _, second := range paired {
			a, b := byName[first]._Do, byName[second]._Do
			ops = append(ops, _HookOp{first + "+" + second, func(c CompositeByteBuf) { a(c); b(c) }})
		}
	}
	return ops
}

// _HookShapes builds composites with and without parts, a tail, an empty
// tail, a reader inside a part, and marks.
func _HookShapes() (shapes map[string]func() *defaultCompositeByteBuf) {
	parts := func() *defaultCompositeByteBuf {
		return NewCompositeByteBuf(bb("xy"), bb("z"), bb("w")).(*defaultCompositeByteBuf)
	}
	return map[string]func() *defaultCompositeByteBuf{
		"empty": func() *defaultCompositeByteBuf { return NewCompositeByteBuf().(*defaultCompositeByteBuf) },
		"tail": func() *defaultCompositeByteBuf {
			c := NewCompositeByteBuf().(*defaultCompositeByteBuf)
			c.WriteString("abc")
			return c
		},
		"skipped_tail": func() *defaultCompositeByteBuf {
			c := NewCompositeByteBuf().(*defaultCompositeByteBuf)
			c.WriteString("abc")
			c.Skip(1)
			return c
		},
		"parts": parts,
		"parts_tail": func() *defaultCompositeByteBuf {
			c := parts()
			c.WriteString("ab")
			return c
		},
		"empty_tail": func() *defaultCompositeByteBuf {
			c := parts()
			c.EnsureCapacity(16)
			return c
		},
		"reader_mid": func() *defaultCompositeByteBuf {
			c := parts()
			c.WriteString("ab")
			c.Skip(1)
			return c
		},
		"marks": func() *defaultCompositeByteBuf {
			c := parts()
			c.MarkWriterIndex()
			c.WriteString("ab")
			c.Skip(1).MarkReaderIndex().Skip(2)
			return c
		},
	}
}

func TestAddComponentRestoresStructure(t *testing.T) {
	// Each entry fails once the hook has run, after other components were
	// added or not, on a reallocated or on the same component array.
	noop := func(c CompositeByteBuf) {}
	entries := []struct {
		_Name string
		_Room bool
		_Add  func(c CompositeByteBuf, hook func(pass bool) ByteBuf)
	}{
		{"single", false, func(c CompositeByteBuf, hook func(bool) ByteBuf) { c.AddComponent(hook(false)) }},
		{"one_arg", false, func(c CompositeByteBuf, hook func(bool) ByteBuf) { c.AddComponents(hook(false)) }},
		{"after", false, func(c CompositeByteBuf, hook func(bool) ByteBuf) { c.AddComponents(bb("s"), hook(false)) }},
		{"room_before", true, func(c CompositeByteBuf, hook func(bool) ByteBuf) { c.AddComponents(hook(false), bb("s")) }},
		{"room_after", true, func(c CompositeByteBuf, hook func(bool) ByteBuf) { c.AddComponents(bb("s"), hook(false)) }},
		{"passed", false, func(c CompositeByteBuf, hook func(bool) ByteBuf) {
			c.AddComponents(hook(true), _HookBuf{CompositeByteBuf: c, _Do: noop})
		}},
		{"room_passed", true, func(c CompositeByteBuf, hook func(bool) ByteBuf) {
			c.AddComponents(hook(true), _HookBuf{CompositeByteBuf: c, _Do: noop})
		}},
	}
	for shapeName, shape := range _HookShapes() {
		for _, op := range _HookOps() {
			for _, entry := range entries {
				for _, inLength := range []bool{false, true} {
					name := fmt.Sprintf("%s/%s/%s/length=%v", shapeName, op._Name, entry._Name, inLength)
					c := shape()
					if entry._Room {
						c.components = slices.Grow(c.components, 8)
					}
					content := string(c.BytesCopy())
					before := _CompositeState(c)
					hook := func(pass bool) ByteBuf { return _HookBuf{c, inLength, pass, op._Do} }

					require.PanicsWithValue(t, io.ErrUnexpectedEOF, func() { entry._Add(c, hook) }, name)
					require.Equal(t, before, _CompositeState(c), name)

					// Only writes after rolling back into the tail reuse its
					// storage, so only they overwrite content, which stays.
					restored := string(c.BytesCopy())
					if !strings.HasPrefix(op._Name, "rollback+") {
						require.Equal(t, content, restored, name)
					}
					c.WriteString("d")
					require.Equal(t, restored+"d", string(c.BytesCopy()), name)
				}
			}
		}
	}
}

func TestAddComponentKeepsHookChanges(t *testing.T) {
	// A hook that returns keeps its changes, as when they are made directly.
	for shapeName, shape := range _HookShapes() {
		for _, op := range _HookOps() {
			for _, batch := range []bool{false, true} {
				for _, inLength := range []bool{false, true} {
					name := fmt.Sprintf("%s/%s/batch=%v/length=%v", shapeName, op._Name, batch, inLength)
					c, want := shape(), shape()
					hook := _HookBuf{c, inLength, true, op._Do}
					if batch {
						c.components = slices.Grow(c.components, 8)
						want.components = slices.Grow(want.components, 8)
						c.AddComponents(bb("s"), hook)
						want.AddComponent(bb("s"))
					} else {
						c.AddComponent(hook)
					}
					op._Do(want)
					want.AddComponent(bb("h"))
					require.Equal(t, string(want.BytesCopy()), string(c.BytesCopy()), name)
					require.Equal(t, [5]int{want.readerIdx, want.writerIdx, want.prevReaderIdx, want.prevWriterIdx, want.Cap()},
						[5]int{c.readerIdx, c.writerIdx, c.prevReaderIdx, c.prevWriterIdx, c.Cap()}, name)
					require.False(t, c._Pinned, name)
				}
			}
		}
	}
}

func TestCompositeEditsInPlace(t *testing.T) {
	// Without a pending add, compacting and rolling back reuse the array.
	parts := make([]ByteBuf, 64)
	for i := range parts {
		parts[i] = bb("x")
	}
	c := NewCompositeByteBuf(parts...)
	extra := bb("y")
	require.Zero(t, testing.AllocsPerRun(20, func() { c.Skip(1).Compact() }))
	require.Zero(t, testing.AllocsPerRun(20, func() { c.MarkWriterIndex().(CompositeByteBuf).AddComponent(extra).ResetWriterIndex() }))
}

func TestWriteReaderReserveNearLimit(t *testing.T) {
	for _, room := range []int{0, 1, 2, 4095, 4096} {
		for _, known := range []bool{false, true} {
			// Only the tail's "A" is readable, room bytes below math.MaxInt.
			c := NewCompositeByteBuf(bb("xyz")).(*defaultCompositeByteBuf)
			end := math.MaxInt - room - 1
			c.components[0].endOffset = end
			c.readerIdx, c.writerIdx = end, end
			c.WriteString("A")
			view := c.Bytes()
			data := "B"[:min(room, 1)]
			var src io.Reader = struct{ ByteBuf }{NewByteBufString(data)}
			if known {
				src = NewByteBufString(data)
			}
			c.WriteReader(src)
			view[0] = 'X'

			// An unknown length reserves 4 KiB however little room is left,
			// even none, so the shared tail detaches; a known length fits in
			// place.
			want := "A" + data
			if known {
				want = "X" + data
			}
			require.Equal(t, want, string(c.BytesCopy()))
			require.Equal(t, math.MaxInt-room+len(data), c.WriterIndex())
		}
	}

	// A longer source is rejected before any read.
	c := NewCompositeByteBuf(bb("xyz")).(*defaultCompositeByteBuf)
	c.components[0].endOffset = math.MaxInt - 1
	c.readerIdx, c.writerIdx = math.MaxInt-1, math.MaxInt-1
	src := NewByteBufString("BC")
	require.PanicsWithValue(t, ErrInsufficientSize, func() { c.WriteReader(struct{ ByteBuf }{src}) })
	require.Equal(t, 2, src.ReadableBytes())
	require.Equal(t, math.MaxInt-1, c.WriterIndex())
}

func TestAddComponentLimitBeforeBytes(t *testing.T) {
	// c holds two shared bytes at the last representable offsets.
	own := []byte("xy")
	c := NewCompositeByteBuf(NewSharedByteBuf(own[:1]), NewSharedByteBuf(own[1:])).(*defaultCompositeByteBuf)
	c.components[0].endOffset = math.MaxInt - 2
	c.components[1].endOffset = math.MaxInt - 1
	c.readerIdx = math.MaxInt - 3
	c.writerIdx = math.MaxInt - 1

	// Rejected wrappers are not consolidated, so both keep their aliases. A
	// wrapper of c that understates its length consolidates c in Bytes, which
	// the rejection undoes.
	raw := []byte("ab")
	src := NewCompositeByteBuf(NewSharedByteBuf(raw[:1]), NewSharedByteBuf(raw[1:]))
	calls := 0
	for _, part := range []ByteBuf{_EmbeddedComposite{src}, _CountingBuf{src, &calls}, _EmbeddedComposite{c}, _SizedBuf{c, 1}} {
		require.PanicsWithValue(t, ErrInsufficientSize, func() { c.AddComponent(part) })
		require.PanicsWithValue(t, ErrInsufficientSize, func() { c.AddComponents(part) })
		require.Equal(t, math.MaxInt-1, c.WriterIndex())
		require.Len(t, c.components, 2)
	}
	require.Zero(t, calls)
	raw[1], own[1] = 'B', 'Y'
	require.Equal(t, "aB", string(src.BytesCopy()))
	require.Equal(t, "xY", string(c.BytesCopy()))

	// The length Bytes returns is checked as well.
	require.PanicsWithValue(t, ErrInsufficientSize, func() { c.AddComponent(_SizedBuf{NewByteBufString("ab"), 1}) })
	require.Equal(t, math.MaxInt-1, c.WriterIndex())
	require.Equal(t, "xY", string(c.BytesCopy()))
}

func TestWriteReaderExternalLimitRestores(t *testing.T) {
	for _, tail := range []bool{false, true} {
		// A wrapper of c that consolidates c while reporting its length, and
		// a plain wrapper, are both rejected before any read.
		for _, wrap := range []func(c ByteBuf) ByteBuf{
			func(c ByteBuf) ByteBuf { return _BytesLength{c} },
			func(c ByteBuf) ByteBuf { return _EmbeddedComposite{c.(CompositeByteBuf)} },
		} {
			own := []byte("xy")
			c := NewCompositeByteBuf(NewSharedByteBuf(own[:1]), NewSharedByteBuf(own[1:])).(*defaultCompositeByteBuf)
			c.components[0].endOffset = math.MaxInt - 2
			c.components[1].endOffset = math.MaxInt - 1
			c.readerIdx = math.MaxInt - 3
			c.writerIdx = math.MaxInt - 1
			if tail {
				c.EnsureCapacity(1)
			}
			c.MarkReaderIndex().MarkWriterIndex()
			before := _CompositeState(c)
			require.PanicsWithValue(t, ErrInsufficientSize, func() { c.WriteReader(wrap(c)) })
			require.Equal(t, before, _CompositeState(c))
			own[0] = 'X'
			require.Equal(t, "Xy", string(c.BytesCopy()))
		}
	}

	// A length that fits is asked once, then read until EOF.
	calls := 0
	src := _HookBuf{NewCompositeByteBuf(bb("a")), true, true, func(CompositeByteBuf) { calls++ }}
	c := NewCompositeByteBuf(bb("x"))
	c.WriteReader(src)
	require.Equal(t, 1, calls)
	require.Equal(t, "xa", string(c.BytesCopy()))
}

func TestMarkAtIndexLimit(t *testing.T) {
	// Index-only operations at math.MaxInt must not wrap the mark.
	b := &DefaultByteBuf{readerIndex: math.MaxInt, writerIndex: math.MaxInt}
	b.MarkWriterIndex().ResetWriterIndex()
	require.Zero(t, b.ResetReaderIndex().ReaderIndex())

	b.readerIndex = math.MaxInt
	b.MarkReaderIndex().MarkWriterIndex().ResetWriterIndex()
	require.Equal(t, math.MaxInt, b.ResetReaderIndex().ReaderIndex())

	// Rolling the writer back before the mark moves the mark to the writer.
	b.readerIndex, b.writerIndex = 5, 3
	b.MarkReaderIndex().MarkWriterIndex()
	b.writerIndex = 9
	b.ResetWriterIndex()
	require.Equal(t, 3, b.ResetReaderIndex().ReaderIndex())
}
