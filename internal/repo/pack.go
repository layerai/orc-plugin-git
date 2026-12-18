package repo

import (
	"bytes"
	"compress/zlib"
	"crypto/sha1" //nolint:gosec // packs end with a SHA-1 checksum.
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
)

// ---- pkt-lines ----

// pkt frames a line of git's protocol: its length, in four hex digits, then
// the line.
func pkt(line string) []byte {
	return fmt.Appendf(nil, "%04x%s", len(line)+4, line)
}

const (
	flushPkt = "0000"
	delimPkt = "0001"
)

// pktKind is what a pkt-line was: data, or one of the special packets.
type pktKind int

const (
	pktData pktKind = iota
	pktFlush
	pktDelim
	pktEnd
)

// pktReader reads pkt-lines from a reply.
type pktReader struct{ rest []byte }

func (r *pktReader) next() (pktKind, []byte, error) {
	if len(r.rest) < 4 {
		return 0, nil, io.ErrUnexpectedEOF
	}
	n, err := strconv.ParseUint(string(r.rest[:4]), 16, 16)
	if err != nil {
		return 0, nil, fmt.Errorf("a malformed pkt-line: %q", r.rest[:4])
	}
	switch n {
	case 0:
		r.rest = r.rest[4:]
		return pktFlush, nil, nil
	case 1:
		r.rest = r.rest[4:]
		return pktDelim, nil, nil
	case 2:
		r.rest = r.rest[4:]
		return pktEnd, nil, nil
	}
	if n < 4 || int(n) > len(r.rest) {
		return 0, nil, fmt.Errorf("a pkt-line of %d bytes in %d", n, len(r.rest))
	}
	data := r.rest[4:n]
	r.rest = r.rest[n:]
	if line, ok := bytes.CutPrefix(data, []byte("ERR ")); ok {
		return 0, nil, fmt.Errorf("the server said: %s", bytes.TrimSpace(line))
	}
	return pktData, data, nil
}

// ---- Writing packs ----

// writePack packs objects whole, compressed, with no deltas.
func writePack(objects []object) []byte {
	var b bytes.Buffer
	b.WriteString("PACK")
	_ = binary.Write(&b, binary.BigEndian, uint32(2))
	_ = binary.Write(&b, binary.BigEndian, uint32(len(objects)))

	for _, o := range objects {
		size := len(o.data)
		c := byte(o.typ<<4) | byte(size&0x0f)
		size >>= 4
		for size > 0 {
			b.WriteByte(c | 0x80)
			c = byte(size & 0x7f)
			size >>= 7
		}
		b.WriteByte(c)

		z := zlib.NewWriter(&b)
		_, _ = z.Write(o.data)
		_ = z.Close()
	}

	sum := sha1.Sum(b.Bytes()) //nolint:gosec // the pack format's checksum.
	b.Write(sum[:])
	return b.Bytes()
}

// ---- Reading packs ----

// readPack reads every object in a pack, resolving deltas against objects
// in the same pack, and returns them by ID.
func readPack(data []byte) (map[string]object, error) {
	if len(data) < 12 || string(data[:4]) != "PACK" {
		return nil, errors.New("the reply holds no pack")
	}
	count := binary.BigEndian.Uint32(data[8:12])

	type raw struct {
		typ     int
		data    []byte
		baseOfs int
		baseID  string
	}
	byOffset := map[int]*raw{}
	order := make([]int, 0, count)

	r := bytes.NewReader(data)
	_, _ = r.Seek(12, io.SeekStart)
	for range count {
		offset := len(data) - r.Len()

		c, err := r.ReadByte()
		if err != nil {
			return nil, errors.New("a truncated pack")
		}
		typ := int(c>>4) & 7
		for c&0x80 != 0 {
			if c, err = r.ReadByte(); err != nil {
				return nil, errors.New("a truncated pack")
			}
		}

		o := &raw{typ: typ}
		switch typ {
		case typeOfsDelta:
			c, err := r.ReadByte()
			if err != nil {
				return nil, errors.New("a truncated pack")
			}
			back := int(c & 0x7f)
			for c&0x80 != 0 {
				if c, err = r.ReadByte(); err != nil {
					return nil, errors.New("a truncated pack")
				}
				back = (back+1)<<7 | int(c&0x7f)
			}
			o.baseOfs = offset - back
		case typeRefDelta:
			id := make([]byte, 20)
			if _, err := io.ReadFull(r, id); err != nil {
				return nil, errors.New("a truncated pack")
			}
			o.baseID = hex.EncodeToString(id)
		}

		// A bytes.Reader is an io.ByteReader, so the decompressor reads no
		// further than the object's end.
		z, err := zlib.NewReader(r)
		if err != nil {
			return nil, fmt.Errorf("an object in the pack: %w", err)
		}
		if o.data, err = io.ReadAll(z); err != nil {
			return nil, fmt.Errorf("an object in the pack: %w", err)
		}

		byOffset[offset] = o
		order = append(order, offset)
	}

	objects := map[string]object{}
	resolved := map[int]object{}
	var resolve func(offset int, depth int) (object, error)
	resolve = func(offset int, depth int) (object, error) {
		if o, ok := resolved[offset]; ok {
			return o, nil
		}
		o := byOffset[offset]
		if o == nil || depth > 1000 {
			return object{}, errors.New("a delta whose base is not in the pack")
		}

		var out object
		switch o.typ {
		case typeOfsDelta, typeRefDelta:
			base, ok := objects[o.baseID]
			if o.typ == typeOfsDelta {
				b, err := resolve(o.baseOfs, depth+1)
				if err != nil {
					return object{}, err
				}
				base, ok = b, true
			}
			if !ok {
				return object{}, errors.New("a delta whose base is not in the pack")
			}
			patched, err := applyDelta(base.data, o.data)
			if err != nil {
				return object{}, err
			}
			out = object{typ: base.typ, data: patched}
		default:
			out = object{typ: o.typ, data: o.data}
		}

		resolved[offset] = out
		objects[out.id()] = out
		return out, nil
	}

	// A ref delta may name a base that comes later: resolve until nothing
	// more resolves.
	for pending := order; len(pending) > 0; {
		var later []int
		for _, offset := range pending {
			if _, err := resolve(offset, 0); err != nil {
				later = append(later, offset)
			}
		}
		if len(later) == len(pending) {
			_, err := resolve(later[0], 0)
			return nil, err
		}
		pending = later
	}

	return objects, nil
}

// applyDelta rebuilds an object from its base and a delta.
func applyDelta(base, delta []byte) ([]byte, error) {
	bad := errors.New("a malformed delta")
	r := bytes.NewReader(delta)
	varint := func() (int, error) {
		n, shift := 0, 0
		for {
			c, err := r.ReadByte()
			if err != nil {
				return 0, bad
			}
			n |= int(c&0x7f) << shift
			shift += 7
			if c&0x80 == 0 {
				return n, nil
			}
		}
	}

	srcSize, err := varint()
	if err != nil || srcSize != len(base) {
		return nil, bad
	}
	dstSize, err := varint()
	if err != nil {
		return nil, bad
	}

	out := make([]byte, 0, dstSize)
	for r.Len() > 0 {
		op, _ := r.ReadByte()
		if op&0x80 == 0 {
			if op == 0 {
				return nil, bad
			}
			chunk := make([]byte, op)
			if _, err := io.ReadFull(r, chunk); err != nil {
				return nil, bad
			}
			out = append(out, chunk...)
			continue
		}

		var offset, size int
		for i := range 4 {
			if op&(1<<i) != 0 {
				c, err := r.ReadByte()
				if err != nil {
					return nil, bad
				}
				offset |= int(c) << (8 * i)
			}
		}
		for i := range 3 {
			if op&(0x10<<i) != 0 {
				c, err := r.ReadByte()
				if err != nil {
					return nil, bad
				}
				size |= int(c) << (8 * i)
			}
		}
		if size == 0 {
			size = 0x10000
		}
		if offset+size > len(base) {
			return nil, bad
		}
		out = append(out, base[offset:offset+size]...)
	}

	if len(out) != dstSize {
		return nil, bad
	}
	return out, nil
}
