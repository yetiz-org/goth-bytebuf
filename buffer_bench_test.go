package buf

import (
	"bytes"
	"io"
	"testing"
)

func BenchmarkBufferPaths(b *testing.B) {
	parts := make([]ByteBuf, 4096)
	for i := range parts {
		parts[i] = NewSharedByteBuf(make([]byte, 16))
	}
	b.Run("seek", func(b *testing.B) {
		c := NewCompositeByteBuf(parts...)
		last := int64(c.WriterIndex() - 1)
		for b.Loop() {
			c.WriteAt([]byte{1}, last)
			c.WriteAt([]byte{2}, 0)
		}
	})
	b.Run("sequential", func(b *testing.B) {
		c := NewCompositeByteBuf(parts...)
		size := c.ReadableBytes()
		for b.Loop() {
			c.ResetReaderIndex()
			for range size {
				c.MustReadByte()
			}
		}
	})
	b.Run("slice", func(b *testing.B) {
		c := NewCompositeByteBuf(parts...)
		for b.Loop() {
			_ = c.Slice(42, 4096)
		}
	})
	b.Run("copy", func(b *testing.B) {
		c := NewCompositeByteBuf(parts...)
		for b.Loop() {
			c.ResetReaderIndex()
			_ = c.ReadByteBuf(4096)
		}
	})
	b.Run("drain", func(b *testing.B) {
		c := NewCompositeByteBuf(parts...)
		size := int64(c.ReadableBytes())
		for b.Loop() {
			c.ResetReaderIndex()
			if n, err := c.WriteTo(io.Discard); err != nil || n != size {
				b.Fatal("incomplete drain")
			}
		}
	})
	b.Run("reader", func(b *testing.B) {
		p := make([]byte, 65536)
		var r bytes.Reader
		for b.Loop() {
			r.Reset(p)
			EmptyByteBuf().WriteReader(&r)
		}
	})
	b.Run("span", func(b *testing.B) {
		c := NewCompositeByteBuf(parts...)
		p := make([]byte, 64)
		for b.Loop() {
			c.WriteAt(p, 8)
		}
	})
	b.Run("gap", func(b *testing.B) {
		for b.Loop() {
			NewCompositeByteBuf().WriteAt([]byte{1}, 65535)
		}
	})
	b.Run("empty", func(b *testing.B) {
		empty := make([]ByteBuf, len(parts))
		for i := range empty {
			empty[i] = NewSharedByteBuf(nil)
		}
		for b.Loop() {
			_ = NewCompositeByteBuf(empty...)
		}
	})
}
