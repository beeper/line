package thrift

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"strconv"
)

const (
	tmcTypeStringIDDelta = 16
	tmcTypeStringTable   = 17
)

var tmcHuffmanTree = func() [512]byte {
	var tree [512]byte
	add := func(bitsStr string, typeID byte) {
		node := 0
		for i := 0; i < len(bitsStr); i++ {
			if bitsStr[i] == '0' {
				node = (node << 1) + 1
			} else {
				node = (node << 1) + 2
			}
		}
		tree[node] = typeID
	}
	add("1011", byte(TypeBool))
	add("10101001", byte(TypeByte))
	add("10101000", byte(TypeDouble))
	add("1010111", byte(TypeI16))
	add("01", byte(TypeI32))
	add("00", byte(TypeI64))
	add("10100", byte(TypeString))
	add("1101", byte(TypeStruct))
	add("1010110", byte(TypeMap))
	add("1010101", byte(TypeSet))
	add("1100", byte(TypeList))
	add("111", tmcTypeStringIDDelta)
	add("100", tmcTypeStringTable)
	return tree
}()

type moreCompactReader struct {
	data         []byte
	pos          int
	types        []byte
	typeIdx      int
	stringTable  []string
	lastStringID int64
}

// ReadMoreCompact decodes a LINE TMoreCompactProtocol payload (used in /PUSH sync frames).
func ReadMoreCompact(data []byte) (Struct, error) {
	if len(data) <= 4 {
		return nil, fmt.Errorf("tmc: payload too short (%d bytes)", len(data))
	}
	r := &moreCompactReader{
		data: data,
		pos:  3,
	}
	headerLen, err := r.readUvarint()
	if err != nil {
		return nil, fmt.Errorf("tmc: header length: %w", err)
	}
	if headerLen > uint64(len(r.data)-r.pos) {
		return nil, fmt.Errorf("tmc: header length %d exceeds payload", headerLen)
	}
	headerBytes := r.data[r.pos : r.pos+int(headerLen)]
	r.pos += int(headerLen)

	r.types = make([]byte, 0, int(headerLen)*2)
	node := 0
	for _, b := range headerBytes {
		for mask := byte(0x80); mask != 0; mask >>= 1 {
			if b&mask == 0 {
				node = (node << 1) + 1
			} else {
				node = (node << 1) + 2
			}
			if node >= len(tmcHuffmanTree) {
				return nil, errors.New("tmc: invalid huffman code in header")
			}
			if t := tmcHuffmanTree[node]; t != 0 {
				r.types = append(r.types, t)
				node = 0
			}
		}
	}

	tableSize, err := r.readUvarint()
	if err != nil {
		return nil, fmt.Errorf("tmc: string table size: %w", err)
	}
	if tableSize > uint64(len(r.data)-r.pos)/17 {
		return nil, fmt.Errorf("tmc: string table size %d exceeds payload", tableSize)
	}
	r.stringTable = make([]string, 0, tableSize)
	for range tableSize {
		prefix := r.data[r.pos]
		mid := string(prefix) + hex.EncodeToString(r.data[r.pos+1:r.pos+17])
		r.stringTable = append(r.stringTable, mid)
		r.pos += 17
	}

	bitmap, err := r.readUvarint()
	if err != nil {
		return nil, fmt.Errorf("tmc: root bitmap: %w", err)
	}
	out := make(Struct)
	if bitmap == 0 {
		return out, nil
	}
	if bitmap == 1 || bitmap == 2 {
		fids := decodeFieldBitmap(bitmap)
		fid := fids[0]
		ft, err := r.nextType()
		if err != nil {
			return nil, err
		}
		val, err := r.readValue(ft, 0)
		if err != nil {
			return nil, err
		}
		out[fid] = val
		return out, nil
	}
	ft, err := r.nextType()
	if err != nil {
		return nil, err
	}
	val, err := r.readValue(ft, 0)
	if err != nil {
		return nil, err
	}
	if st, ok := val.(Struct); ok {
		return nil, fmt.Errorf("tmc: unexpected root bitmap %d (type=%d, fields=%v)", bitmap, ft, st.FieldIDs())
	}
	return nil, fmt.Errorf("tmc: unexpected root bitmap %d (type=%d)", bitmap, ft)
}

func decodeFieldBitmap(bitmap uint64) []int16 {
	var fids []int16
	for bitmap != 0 {
		tz := bits.TrailingZeros64(bitmap)
		fids = append(fids, int16(tz))
		bitmap &= bitmap - 1
	}
	return fids
}

func (r *moreCompactReader) nextType() (byte, error) {
	if r.typeIdx >= len(r.types) {
		return 0, errors.New("tmc: type sequence exhausted")
	}
	t := r.types[r.typeIdx]
	r.typeIdx++
	return t, nil
}

func (r *moreCompactReader) readByte() (byte, error) {
	if r.pos >= len(r.data) {
		return 0, errors.New("tmc: unexpected EOF")
	}
	b := r.data[r.pos]
	r.pos++
	return b, nil
}

func (r *moreCompactReader) readUvarint() (uint64, error) {
	v, n := binary.Uvarint(r.data[r.pos:])
	if n <= 0 {
		return 0, errors.New("tmc: invalid varint")
	}
	r.pos += n
	return v, nil
}

func (r *moreCompactReader) readValue(typeID byte, depth int) (any, error) {
	if depth > maxNestingDepth {
		return nil, errors.New("tmc: max nesting depth exceeded")
	}
	switch typeID {
	case byte(TypeBool):
		v, err := r.readUvarint()
		return v != 0, err
	case byte(TypeByte):
		b, err := r.readByte()
		return int8(b), err
	case byte(TypeDouble):
		if r.pos+8 > len(r.data) {
			return nil, errors.New("tmc: unexpected EOF reading double")
		}
		v := binary.LittleEndian.Uint64(r.data[r.pos : r.pos+8])
		r.pos += 8
		return math.Float64frombits(v), nil
	case byte(TypeI16):
		v, err := r.readUvarint()
		return int16(zigzagDecode32(uint32(v))), err
	case byte(TypeI32):
		v, err := r.readUvarint()
		return zigzagDecode32(uint32(v)), err
	case byte(TypeI64):
		v, err := r.readUvarint()
		return zigzagDecode64(v), err
	case byte(TypeString):
		n, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		if n > uint64(len(r.data)-r.pos) {
			return nil, fmt.Errorf("tmc: string length %d exceeds remaining bytes", n)
		}
		out := make([]byte, n)
		copy(out, r.data[r.pos:r.pos+int(n)])
		r.pos += int(n)
		return out, nil
	case byte(TypeStruct):
		bitmap, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		fids := decodeFieldBitmap(bitmap)
		st := make(Struct, len(fids))
		for _, fid := range fids {
			ft, err := r.nextType()
			if err != nil {
				return nil, err
			}
			val, err := r.readValue(ft, depth+1)
			if err != nil {
				return nil, err
			}
			st[fid] = val
		}
		return st, nil
	case byte(TypeMap):
		size, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		if size == 0 {
			return []MapEntry(nil), nil
		}
		kv, err := r.readByte()
		if err != nil {
			return nil, err
		}
		kt, err := ttypeFromCompact(kv >> 4)
		if err != nil {
			return nil, err
		}
		vt, err := ttypeFromCompact(kv & 0x0f)
		if err != nil {
			return nil, err
		}
		if size > uint64(len(r.data)-r.pos) {
			return nil, fmt.Errorf("tmc: map size %d exceeds remaining bytes", size)
		}
		entries := make([]MapEntry, 0, size)
		for range size {
			k, err := r.readValue(byte(kt), depth+1)
			if err != nil {
				return nil, err
			}
			v, err := r.readValue(byte(vt), depth+1)
			if err != nil {
				return nil, err
			}
			entries = append(entries, MapEntry{Key: k, Value: v})
		}
		return entries, nil
	case byte(TypeSet), byte(TypeList):
		hdr, err := r.readByte()
		if err != nil {
			return nil, err
		}
		count := uint64(hdr >> 4)
		et, err := ttypeFromCompact(hdr & 0x0f)
		if err != nil {
			return nil, err
		}
		if count == 15 {
			count, err = r.readUvarint()
			if err != nil {
				return nil, err
			}
		}
		if count > uint64(len(r.data)-r.pos) {
			return nil, fmt.Errorf("tmc: list size %d exceeds remaining bytes", count)
		}
		items := make([]any, 0, count)
		for range count {
			v, err := r.readValue(byte(et), depth+1)
			if err != nil {
				return nil, err
			}
			items = append(items, v)
		}
		return items, nil
	case tmcTypeStringIDDelta:
		raw, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		r.lastStringID += zigzagDecode64(raw)
		return []byte(strconv.FormatInt(r.lastStringID, 10)), nil
	case tmcTypeStringTable:
		idx, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		if idx >= uint64(len(r.stringTable)) {
			return nil, fmt.Errorf("tmc: string table index %d out of range (%d)", idx, len(r.stringTable))
		}
		return []byte(r.stringTable[idx]), nil
	default:
		return nil, fmt.Errorf("tmc: unsupported type %d", typeID)
	}
}
