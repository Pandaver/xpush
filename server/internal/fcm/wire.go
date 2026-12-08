package fcm

import (
	"errors"
	"io"
)

// Minimal proto2 wire encoder/decoder for the MCS messages XPush uses.
// Field numbers follow Chromium google_apis/gcm/protocol/mcs.proto.
// Only the fields the relay needs are modelled; unknown fields are skipped.

const (
	wireVarint = 0
	wireI64    = 1
	wireBytes  = 2
	wireI32    = 5
)

type pbWriter struct{ b []byte }

func (w *pbWriter) uvarint(x uint64) {
	for x >= 0x80 {
		w.b = append(w.b, byte(x)|0x80)
		x >>= 7
	}
	w.b = append(w.b, byte(x))
}

func (w *pbWriter) key(field, wire int) { w.uvarint(uint64(field)<<3 | uint64(wire)) }

// varint writes an integer field (int32/int64/bool/enum). Always emitted.
func (w *pbWriter) varint(field int, v uint64) {
	w.key(field, wireVarint)
	w.uvarint(v)
}

// str writes a length-delimited string field. Always emitted (even if empty),
// which proto2 requires for set required fields.
func (w *pbWriter) str(field int, s string) {
	w.key(field, wireBytes)
	w.uvarint(uint64(len(s)))
	w.b = append(w.b, s...)
}

// raw writes a length-delimited bytes field (sub-message or []byte).
func (w *pbWriter) raw(field int, b []byte) {
	w.key(field, wireBytes)
	w.uvarint(uint64(len(b)))
	w.b = append(w.b, b...)
}

type pbReader struct {
	b []byte
	i int
}

func (r *pbReader) eof() bool { return r.i >= len(r.b) }

func (r *pbReader) uvarint() (uint64, error) {
	var x uint64
	var s uint
	for n := 0; ; n++ {
		if r.i >= len(r.b) {
			return 0, io.ErrUnexpectedEOF
		}
		c := r.b[r.i]
		r.i++
		if n == 9 && c > 1 {
			return 0, errors.New("fcm: varint overflows 64 bits")
		}
		x |= uint64(c&0x7f) << s
		if c < 0x80 {
			return x, nil
		}
		s += 7
	}
}

// key reads a field key, returning field number and wire type.
func (r *pbReader) key() (field, wire int, err error) {
	k, err := r.uvarint()
	if err != nil {
		return 0, 0, err
	}
	return int(k >> 3), int(k & 7), nil
}

// bytes reads a length-delimited value, returning a slice into the buffer.
func (r *pbReader) bytes() ([]byte, error) {
	n, err := r.uvarint()
	if err != nil {
		return nil, err
	}
	if n > uint64(len(r.b)-r.i) {
		return nil, io.ErrUnexpectedEOF
	}
	b := r.b[r.i : r.i+int(n)]
	r.i += int(n)
	return b, nil
}

// skip discards the current field's value given its wire type.
func (r *pbReader) skip(wire int) error {
	switch wire {
	case wireVarint:
		_, err := r.uvarint()
		return err
	case wireI64:
		if r.i+8 > len(r.b) {
			return io.ErrUnexpectedEOF
		}
		r.i += 8
		return nil
	case wireBytes:
		_, err := r.bytes()
		return err
	case wireI32:
		if r.i+4 > len(r.b) {
			return io.ErrUnexpectedEOF
		}
		r.i += 4
		return nil
	default:
		return errors.New("fcm: unsupported wire type")
	}
}
