package indexer

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strconv"
)

const maxBencodeDepth = 128

var (
	// ErrInvalidBencode indicates malformed bencode input.
	ErrInvalidBencode = errors.New("invalid bencode")
)

// BencodeRaw represents pre-encoded bencode bytes embedded directly by EncodeBencode.
type BencodeRaw []byte

type bencodeKind uint8

const (
	bencodeKindInt bencodeKind = iota + 1
	bencodeKindBytes
	bencodeKindList
	bencodeKindDict
)

type bencodeDictEntry struct {
	key   string
	value bencodeNode
}

type bencodeNode struct {
	kind  bencodeKind
	raw   []byte
	num   int64
	bytes []byte
	list  []bencodeNode
	dict  []bencodeDictEntry
}

func (n bencodeNode) lookup(key string) (bencodeNode, bool) {
	if n.kind != bencodeKindDict {
		return bencodeNode{}, false
	}
	idx := sort.Search(len(n.dict), func(i int) bool {
		return n.dict[i].key >= key
	})
	if idx < len(n.dict) && n.dict[idx].key == key {
		return n.dict[idx].value, true
	}
	return bencodeNode{}, false
}

func (n bencodeNode) toGo() any {
	switch n.kind {
	case bencodeKindInt:
		return n.num
	case bencodeKindBytes:
		out := make([]byte, len(n.bytes))
		copy(out, n.bytes)
		return out
	case bencodeKindList:
		out := make([]any, len(n.list))
		for i, item := range n.list {
			out[i] = item.toGo()
		}
		return out
	case bencodeKindDict:
		out := make(map[string]any, len(n.dict))
		for _, entry := range n.dict {
			out[entry.key] = entry.value.toGo()
		}
		return out
	default:
		return nil
	}
}

// DecodeBencode strictly decodes a single bencode value into Go primitives
// (int64, []byte, []any, map[string]any).
func DecodeBencode(data []byte) (any, error) {
	node, err := decodeBencodeNode(data)
	if err != nil {
		return nil, err
	}
	return node.toGo(), nil
}

func decodeBencodeNode(data []byte) (bencodeNode, error) {
	if len(data) == 0 {
		return bencodeNode{}, fmt.Errorf("%w: empty input", ErrInvalidBencode)
	}
	d := &bencodeDecoder{data: data}
	node, err := d.parseValue(0)
	if err != nil {
		return bencodeNode{}, err
	}
	if d.pos != len(d.data) {
		return bencodeNode{}, fmt.Errorf("%w: trailing bytes at offset %d", ErrInvalidBencode, d.pos)
	}
	return node, nil
}

type bencodeDecoder struct {
	data []byte
	pos  int
}

func (d *bencodeDecoder) parseValue(depth int) (bencodeNode, error) {
	if depth > maxBencodeDepth {
		return bencodeNode{}, fmt.Errorf("%w: maximum nesting depth %d exceeded", ErrInvalidBencode, maxBencodeDepth)
	}
	if d.pos >= len(d.data) {
		return bencodeNode{}, fmt.Errorf("%w: unexpected end of input at offset %d", ErrInvalidBencode, d.pos)
	}

	switch d.data[d.pos] {
	case 'i':
		return d.parseInt()
	case 'l':
		return d.parseList(depth + 1)
	case 'd':
		return d.parseDict(depth + 1)
	default:
		if d.data[d.pos] >= '0' && d.data[d.pos] <= '9' {
			return d.parseBytes()
		}
		return bencodeNode{}, fmt.Errorf("%w: unexpected byte %q at offset %d", ErrInvalidBencode, d.data[d.pos], d.pos)
	}
}

func (d *bencodeDecoder) parseInt() (bencodeNode, error) {
	start := d.pos
	d.pos++ // skip 'i'

	endRel := bytes.IndexByte(d.data[d.pos:], 'e')
	if endRel < 0 {
		return bencodeNode{}, fmt.Errorf("%w: unterminated integer at offset %d", ErrInvalidBencode, start)
	}
	numBytes := d.data[d.pos : d.pos+endRel]
	if len(numBytes) == 0 {
		return bencodeNode{}, fmt.Errorf("%w: empty integer at offset %d", ErrInvalidBencode, start)
	}

	if err := validateBencodeIntDigits(numBytes, start); err != nil {
		return bencodeNode{}, err
	}

	val, err := strconv.ParseInt(string(numBytes), 10, 64)
	if err != nil {
		return bencodeNode{}, fmt.Errorf("%w: invalid integer at offset %d: %v", ErrInvalidBencode, start, err)
	}

	d.pos += endRel + 1 // consume digits and 'e'
	return bencodeNode{
		kind: bencodeKindInt,
		raw:  d.data[start:d.pos],
		num:  val,
	}, nil
}

func validateBencodeIntDigits(b []byte, offset int) error {
	digits := b
	if b[0] == '-' {
		if len(b) == 1 {
			return fmt.Errorf("%w: invalid negative integer at offset %d", ErrInvalidBencode, offset)
		}
		if b[1] == '0' {
			return fmt.Errorf("%w: leading zero or negative zero in integer at offset %d", ErrInvalidBencode, offset)
		}
		digits = b[1:]
	} else if b[0] == '0' && len(b) > 1 {
		return fmt.Errorf("%w: leading zero in integer at offset %d", ErrInvalidBencode, offset)
	}

	for _, c := range digits {
		if c < '0' || c > '9' {
			return fmt.Errorf("%w: invalid integer character %q at offset %d", ErrInvalidBencode, c, offset)
		}
	}
	return nil
}

func (d *bencodeDecoder) parseBytes() (bencodeNode, error) {
	start := d.pos
	colonRel := bytes.IndexByte(d.data[d.pos:], ':')
	if colonRel <= 0 {
		return bencodeNode{}, fmt.Errorf("%w: missing string length separator at offset %d", ErrInvalidBencode, start)
	}

	lenBytes := d.data[d.pos : d.pos+colonRel]
	if len(lenBytes) > 1 && lenBytes[0] == '0' {
		return bencodeNode{}, fmt.Errorf("%w: leading zero in string length at offset %d", ErrInvalidBencode, start)
	}
	for _, c := range lenBytes {
		if c < '0' || c > '9' {
			return bencodeNode{}, fmt.Errorf("%w: invalid string length at offset %d", ErrInvalidBencode, start)
		}
	}

	length, err := strconv.Atoi(string(lenBytes))
	if err != nil || length < 0 {
		return bencodeNode{}, fmt.Errorf("%w: invalid string length at offset %d", ErrInvalidBencode, start)
	}

	contentStart := d.pos + colonRel + 1
	remaining := len(d.data) - contentStart
	if length > remaining {
		return bencodeNode{}, fmt.Errorf("%w: string length %d exceeds remaining %d bytes at offset %d", ErrInvalidBencode, length, remaining, start)
	}

	d.pos = contentStart + length
	return bencodeNode{
		kind:  bencodeKindBytes,
		raw:   d.data[start:d.pos],
		bytes: d.data[contentStart:d.pos],
	}, nil
}

func (d *bencodeDecoder) parseList(depth int) (bencodeNode, error) {
	start := d.pos
	d.pos++ // skip 'l'

	var items []bencodeNode
	for {
		if d.pos >= len(d.data) {
			return bencodeNode{}, fmt.Errorf("%w: unterminated list at offset %d", ErrInvalidBencode, start)
		}
		if d.data[d.pos] == 'e' {
			d.pos++
			return bencodeNode{
				kind: bencodeKindList,
				raw:  d.data[start:d.pos],
				list: items,
			}, nil
		}
		item, err := d.parseValue(depth)
		if err != nil {
			return bencodeNode{}, err
		}
		items = append(items, item)
	}
}

func (d *bencodeDecoder) parseDict(depth int) (bencodeNode, error) {
	start := d.pos
	d.pos++ // skip 'd'

	var entries []bencodeDictEntry
	var prevKey string
	hasPrev := false

	for {
		if d.pos >= len(d.data) {
			return bencodeNode{}, fmt.Errorf("%w: unterminated dict at offset %d", ErrInvalidBencode, start)
		}
		if d.data[d.pos] == 'e' {
			d.pos++
			return bencodeNode{
				kind: bencodeKindDict,
				raw:  d.data[start:d.pos],
				dict: entries,
			}, nil
		}

		keyOffset := d.pos
		if d.data[d.pos] < '0' || d.data[d.pos] > '9' {
			return bencodeNode{}, fmt.Errorf("%w: dict key must be byte string at offset %d", ErrInvalidBencode, keyOffset)
		}
		keyNode, err := d.parseBytes()
		if err != nil {
			return bencodeNode{}, err
		}
		key := string(keyNode.bytes)
		if hasPrev {
			if key == prevKey {
				return bencodeNode{}, fmt.Errorf("%w: duplicate dict key %q at offset %d", ErrInvalidBencode, key, keyOffset)
			}
			if key < prevKey {
				return bencodeNode{}, fmt.Errorf("%w: unsorted dict key %q after %q at offset %d", ErrInvalidBencode, key, prevKey, keyOffset)
			}
		}
		prevKey = key
		hasPrev = true

		valNode, err := d.parseValue(depth)
		if err != nil {
			return bencodeNode{}, err
		}
		entries = append(entries, bencodeDictEntry{key: key, value: valNode})
	}
}

// EncodeBencode encodes Go values into strict canonical bencode with sorted dictionary keys.
func EncodeBencode(v any) ([]byte, error) {
	var buf bytes.Buffer
	if err := encodeBencodeValue(&buf, v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func encodeBencodeValue(buf *bytes.Buffer, v any) error {
	if v == nil {
		return fmt.Errorf("%w: cannot encode nil value", ErrInvalidBencode)
	}

	switch val := v.(type) {
	case BencodeRaw:
		if len(val) == 0 {
			return fmt.Errorf("%w: empty BencodeRaw", ErrInvalidBencode)
		}
		buf.Write(val)
		return nil
	case int:
		return writeBencodeInt(buf, int64(val))
	case int8:
		return writeBencodeInt(buf, int64(val))
	case int16:
		return writeBencodeInt(buf, int64(val))
	case int32:
		return writeBencodeInt(buf, int64(val))
	case int64:
		return writeBencodeInt(buf, val)
	case uint:
		if uint64(val) > math.MaxInt64 {
			return writeBencodeUint(buf, uint64(val))
		}
		return writeBencodeInt(buf, int64(val))
	case uint8:
		return writeBencodeInt(buf, int64(val))
	case uint16:
		return writeBencodeInt(buf, int64(val))
	case uint32:
		return writeBencodeInt(buf, int64(val))
	case uint64:
		return writeBencodeUint(buf, val)
	case string:
		writeBencodeBytes(buf, []byte(val))
		return nil
	case []byte:
		writeBencodeBytes(buf, val)
		return nil
	case []any:
		buf.WriteByte('l')
		for _, item := range val {
			if err := encodeBencodeValue(buf, item); err != nil {
				return err
			}
		}
		buf.WriteByte('e')
		return nil
	case []string:
		buf.WriteByte('l')
		for _, item := range val {
			writeBencodeBytes(buf, []byte(item))
		}
		buf.WriteByte('e')
		return nil
	case [][]byte:
		buf.WriteByte('l')
		for _, item := range val {
			writeBencodeBytes(buf, item)
		}
		buf.WriteByte('e')
		return nil
	case map[string]any:
		return encodeSortedMap(buf, val)
	case map[string]string:
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		buf.WriteByte('d')
		for _, k := range keys {
			writeBencodeBytes(buf, []byte(k))
			writeBencodeBytes(buf, []byte(val[k]))
		}
		buf.WriteByte('e')
		return nil
	default:
		return encodeBencodeReflect(buf, reflect.ValueOf(v))
	}
}

func encodeSortedMap(buf *bytes.Buffer, m map[string]any) error {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	buf.WriteByte('d')
	for _, k := range keys {
		writeBencodeBytes(buf, []byte(k))
		if err := encodeBencodeValue(buf, m[k]); err != nil {
			return err
		}
	}
	buf.WriteByte('e')
	return nil
}

func encodeBencodeReflect(buf *bytes.Buffer, rv reflect.Value) error {
	for rv.Kind() == reflect.Pointer || rv.Kind() == reflect.Interface {
		if rv.IsNil() {
			return fmt.Errorf("%w: cannot encode nil value", ErrInvalidBencode)
		}
		rv = rv.Elem()
	}

	switch rv.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return writeBencodeInt(buf, rv.Int())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return writeBencodeUint(buf, rv.Uint())
	case reflect.String:
		writeBencodeBytes(buf, []byte(rv.String()))
		return nil
	case reflect.Slice, reflect.Array:
		if rv.Type().Elem().Kind() == reflect.Uint8 {
			if rv.Kind() == reflect.Slice {
				writeBencodeBytes(buf, rv.Bytes())
				return nil
			}
			b := make([]byte, rv.Len())
			for i := range b {
				b[i] = byte(rv.Index(i).Uint())
			}
			writeBencodeBytes(buf, b)
			return nil
		}
		buf.WriteByte('l')
		for i := range rv.Len() {
			if err := encodeBencodeValue(buf, rv.Index(i).Interface()); err != nil {
				return err
			}
		}
		buf.WriteByte('e')
		return nil
	case reflect.Map:
		if rv.Type().Key().Kind() != reflect.String {
			return fmt.Errorf("%w: bencode map keys must be strings, got %s", ErrInvalidBencode, rv.Type().Key())
		}
		mapKeys := rv.MapKeys()
		keys := make([]string, len(mapKeys))
		byKey := make(map[string]reflect.Value, len(mapKeys))
		for i, mk := range mapKeys {
			k := mk.String()
			keys[i] = k
			byKey[k] = rv.MapIndex(mk)
		}
		sort.Strings(keys)
		buf.WriteByte('d')
		for _, k := range keys {
			writeBencodeBytes(buf, []byte(k))
			if err := encodeBencodeValue(buf, byKey[k].Interface()); err != nil {
				return err
			}
		}
		buf.WriteByte('e')
		return nil
	default:
		return fmt.Errorf("%w: unsupported type %s", ErrInvalidBencode, rv.Type())
	}
}

func writeBencodeInt(buf *bytes.Buffer, n int64) error {
	buf.WriteByte('i')
	buf.WriteString(strconv.FormatInt(n, 10))
	buf.WriteByte('e')
	return nil
}

func writeBencodeUint(buf *bytes.Buffer, n uint64) error {
	buf.WriteByte('i')
	buf.WriteString(strconv.FormatUint(n, 10))
	buf.WriteByte('e')
	return nil
}

func writeBencodeBytes(buf *bytes.Buffer, b []byte) {
	buf.WriteString(strconv.Itoa(len(b)))
	buf.WriteByte(':')
	buf.Write(b)
}
