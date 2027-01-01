package thrift

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
)

type Type byte

const (
	TypeStop   Type = 0
	TypeBool   Type = 2
	TypeByte   Type = 3
	TypeDouble Type = 4
	TypeI16    Type = 6
	TypeI32    Type = 8
	TypeI64    Type = 10
	TypeString Type = 11
	TypeStruct Type = 12
	TypeMap    Type = 13
	TypeSet    Type = 14
	TypeList   Type = 15
)

const (
	msgTypeCall      byte = 1
	msgTypeReply     byte = 2
	msgTypeException byte = 3

	compactProtocolID byte = 0x82
	compactVersion    byte = 0x01
	binaryVersionMask      = 0xffff0000
	binaryVersion1         = 0x80010000
)

const maxNestingDepth = 64

type Field struct {
	ID    int16
	Type  Type
	Value any
}

type List struct {
	ElemType Type
	Items    []any
}

type Set struct {
	ElemType Type
	Items    []any
}

type MapEntry struct {
	Key   any
	Value any
}

type Map struct {
	KeyType Type
	ValType Type
	Entries []MapEntry
}

type Struct map[int16]any

func (s Struct) Has(id int16) bool {
	if s == nil {
		return false
	}
	_, ok := s[id]
	return ok
}

func (s Struct) FieldIDs() []int {
	if len(s) == 0 {
		return nil
	}
	ids := make([]int, 0, len(s))
	for id := range s {
		ids = append(ids, int(id))
	}
	slices.Sort(ids)
	return ids
}

func (s Struct) Bytes(id int16) []byte {
	if s == nil {
		return nil
	}
	switch v := s[id].(type) {
	case []byte:
		return v
	case string:
		return []byte(v)
	default:
		return nil
	}
}

func (s Struct) Str(id int16) string {
	if s == nil {
		return ""
	}
	switch v := s[id].(type) {
	case []byte:
		return string(v)
	case string:
		return v
	default:
		return ""
	}
}

func (s Struct) Bool(id int16) bool {
	if s == nil {
		return false
	}
	v, _ := s[id].(bool)
	return v
}

func (s Struct) Byte(id int16) int8 {
	if s == nil {
		return 0
	}
	switch v := s[id].(type) {
	case int8:
		return v
	case int16:
		return int8(v)
	case int32:
		return int8(v)
	case int64:
		return int8(v)
	default:
		return 0
	}
}

func (s Struct) I32(id int16) int32 {
	if s == nil {
		return 0
	}
	switch v := s[id].(type) {
	case int32:
		return v
	case int64:
		return int32(v)
	case int16:
		return int32(v)
	case int8:
		return int32(v)
	case int:
		return int32(v)
	default:
		return 0
	}
}

func (s Struct) I64(id int16) int64 {
	if s == nil {
		return 0
	}
	switch v := s[id].(type) {
	case int64:
		return v
	case int32:
		return int64(v)
	case int16:
		return int64(v)
	case int8:
		return int64(v)
	case int:
		return int64(v)
	default:
		return 0
	}
}

func (s Struct) F64(id int16) float64 {
	if s == nil {
		return 0
	}
	v, _ := s[id].(float64)
	return v
}

func (s Struct) Struct(id int16) Struct {
	if s == nil {
		return nil
	}
	v, _ := s[id].(Struct)
	return v
}

func (s Struct) List(id int16) []any {
	if s == nil {
		return nil
	}
	v, _ := s[id].([]any)
	return v
}

func (s Struct) Map(id int16) []MapEntry {
	if s == nil {
		return nil
	}
	v, _ := s[id].([]MapEntry)
	return v
}

func (s Struct) StringList(id int16) []string {
	items := s.List(id)
	if len(items) == 0 {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, AsString(it))
	}
	return out
}

func (s Struct) IntList(id int16) []int {
	items := s.List(id)
	if len(items) == 0 {
		return nil
	}
	out := make([]int, 0, len(items))
	for _, it := range items {
		out = append(out, int(AsI64(it)))
	}
	return out
}

func (s Struct) StringMap(id int16) map[string]string {
	entries := s.Map(id)
	if len(entries) == 0 {
		return nil
	}
	out := make(map[string]string, len(entries))
	for _, e := range entries {
		out[AsString(e.Key)] = AsString(e.Value)
	}
	return out
}

func AsBytes(v any) []byte {
	switch x := v.(type) {
	case []byte:
		return x
	case string:
		return []byte(x)
	default:
		return nil
	}
}

func AsString(v any) string {
	switch x := v.(type) {
	case []byte:
		return string(x)
	case string:
		return x
	default:
		return ""
	}
}

func AsI64(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case int32:
		return int64(x)
	case int16:
		return int64(x)
	case int8:
		return int64(x)
	case int:
		return int64(x)
	default:
		return 0
	}
}

func AsStruct(v any) Struct {
	st, _ := v.(Struct)
	return st
}

// ApplicationException represents a Thrift TApplicationException reply.
type ApplicationException struct {
	Message string
	Type    int32
}

func (e *ApplicationException) Error() string {
	return fmt.Sprintf("thrift application exception (type %d): %s", e.Type, e.Message)
}

func compactTypeOf(t Type) (byte, error) {
	switch t {
	case TypeStop:
		return 0, nil
	case TypeBool:
		return 2, nil
	case TypeByte:
		return 3, nil
	case TypeI16:
		return 4, nil
	case TypeI32:
		return 5, nil
	case TypeI64:
		return 6, nil
	case TypeDouble:
		return 7, nil
	case TypeString:
		return 8, nil
	case TypeList:
		return 9, nil
	case TypeSet:
		return 10, nil
	case TypeMap:
		return 11, nil
	case TypeStruct:
		return 12, nil
	default:
		return 0, fmt.Errorf("thrift: unsupported type %d", t)
	}
}

func ttypeFromCompact(ct byte) (Type, error) {
	switch ct {
	case 0:
		return TypeStop, nil
	case 1, 2:
		return TypeBool, nil
	case 3:
		return TypeByte, nil
	case 4:
		return TypeI16, nil
	case 5:
		return TypeI32, nil
	case 6:
		return TypeI64, nil
	case 7:
		return TypeDouble, nil
	case 8:
		return TypeString, nil
	case 9:
		return TypeList, nil
	case 10:
		return TypeSet, nil
	case 11:
		return TypeMap, nil
	case 12:
		return TypeStruct, nil
	default:
		return 0, fmt.Errorf("thrift: unknown compact type %d", ct)
	}
}

func zigzagEncode32(n int32) uint32 {
	return uint32((n << 1) ^ (n >> 31))
}

func zigzagEncode64(n int64) uint64 {
	return uint64((n << 1) ^ (n >> 63))
}

func zigzagDecode32(n uint32) int32 {
	return int32((n >> 1) ^ -(n & 1))
}

func zigzagDecode64(n uint64) int64 {
	return int64((n >> 1) ^ -(n & 1))
}

// --- Compact Protocol Writer ---

type compactWriter struct {
	buf bytes.Buffer
}

func WriteCompactCall(method string, seqID int32, fields []Field) ([]byte, error) {
	return writeCompactMessage(method, msgTypeCall, seqID, fields)
}

func WriteCompactReply(method string, seqID int32, fields []Field) ([]byte, error) {
	return writeCompactMessage(method, msgTypeReply, seqID, fields)
}

func writeCompactMessage(method string, msgType byte, seqID int32, fields []Field) ([]byte, error) {
	var w compactWriter
	w.buf.WriteByte(compactProtocolID)
	w.buf.WriteByte((msgType << 5) | compactVersion)
	w.writeUvarint(uint64(uint32(seqID)))
	w.writeUvarint(uint64(len(method)))
	w.buf.WriteString(method)
	if err := w.writeStruct(fields); err != nil {
		return nil, err
	}
	return w.buf.Bytes(), nil
}

func WriteCompactStruct(fields []Field) ([]byte, error) {
	var w compactWriter
	if err := w.writeStruct(fields); err != nil {
		return nil, err
	}
	return w.buf.Bytes(), nil
}

func (w *compactWriter) writeUvarint(v uint64) {
	var tmp [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(tmp[:], v)
	w.buf.Write(tmp[:n])
}

func (w *compactWriter) writeStruct(fields []Field) error {
	var lastID int16
	for _, f := range fields {
		if f.Value == nil {
			continue
		}
		var ct byte
		if f.Type == TypeBool {
			b, ok := f.Value.(bool)
			if !ok {
				return fmt.Errorf("thrift: field %d expects bool, got %T", f.ID, f.Value)
			}
			if b {
				ct = 1
			} else {
				ct = 2
			}
		} else {
			var err error
			ct, err = compactTypeOf(f.Type)
			if err != nil {
				return err
			}
		}
		delta := f.ID - lastID
		if delta > 0 && delta <= 15 {
			w.buf.WriteByte(byte(delta<<4) | ct)
		} else {
			w.buf.WriteByte(ct)
			w.writeUvarint(uint64(zigzagEncode32(int32(f.ID))))
		}
		lastID = f.ID
		if f.Type == TypeBool {
			continue
		}
		if err := w.writeValue(f.Type, f.Value); err != nil {
			return fmt.Errorf("thrift: field %d: %w", f.ID, err)
		}
	}
	w.buf.WriteByte(0)
	return nil
}

func (w *compactWriter) writeValue(t Type, v any) error {
	switch t {
	case TypeBool:
		b, ok := v.(bool)
		if !ok {
			return fmt.Errorf("expected bool, got %T", v)
		}
		if b {
			w.buf.WriteByte(1)
		} else {
			w.buf.WriteByte(0)
		}
	case TypeByte:
		switch x := v.(type) {
		case int8:
			w.buf.WriteByte(byte(x))
		case byte:
			w.buf.WriteByte(x)
		case int:
			w.buf.WriteByte(byte(x))
		case int32:
			w.buf.WriteByte(byte(x))
		default:
			return fmt.Errorf("expected byte, got %T", v)
		}
	case TypeI16:
		w.writeUvarint(uint64(zigzagEncode32(int32(toInt64(v)))))
	case TypeI32:
		w.writeUvarint(uint64(zigzagEncode32(int32(toInt64(v)))))
	case TypeI64:
		w.writeUvarint(zigzagEncode64(toInt64(v)))
	case TypeDouble:
		f, ok := v.(float64)
		if !ok {
			return fmt.Errorf("expected float64, got %T", v)
		}
		var b [8]byte
		binary.LittleEndian.PutUint64(b[:], math.Float64bits(f))
		w.buf.Write(b[:])
	case TypeString:
		switch x := v.(type) {
		case string:
			w.writeUvarint(uint64(len(x)))
			w.buf.WriteString(x)
		case []byte:
			w.writeUvarint(uint64(len(x)))
			w.buf.Write(x)
		default:
			return fmt.Errorf("expected string or []byte, got %T", v)
		}
	case TypeStruct:
		fields, ok := v.([]Field)
		if !ok {
			return fmt.Errorf("expected []Field, got %T", v)
		}
		return w.writeStruct(fields)
	case TypeList:
		l, ok := v.(List)
		if !ok {
			return fmt.Errorf("expected List, got %T", v)
		}
		return w.writeCollection(l.ElemType, l.Items)
	case TypeSet:
		s, ok := v.(Set)
		if !ok {
			return fmt.Errorf("expected Set, got %T", v)
		}
		return w.writeCollection(s.ElemType, s.Items)
	case TypeMap:
		m, ok := v.(Map)
		if !ok {
			return fmt.Errorf("expected Map, got %T", v)
		}
		w.writeUvarint(uint64(len(m.Entries)))
		if len(m.Entries) == 0 {
			return nil
		}
		kt, err := compactTypeOf(m.KeyType)
		if err != nil {
			return err
		}
		vt, err := compactTypeOf(m.ValType)
		if err != nil {
			return err
		}
		w.buf.WriteByte((kt << 4) | vt)
		for _, e := range m.Entries {
			if err := w.writeValue(m.KeyType, e.Key); err != nil {
				return err
			}
			if err := w.writeValue(m.ValType, e.Value); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unsupported type %d", t)
	}
	return nil
}

func (w *compactWriter) writeCollection(elemType Type, items []any) error {
	et, err := compactTypeOf(elemType)
	if err != nil {
		return err
	}
	if len(items) < 15 {
		w.buf.WriteByte(byte(len(items)<<4) | et)
	} else {
		w.buf.WriteByte(0xf0 | et)
		w.writeUvarint(uint64(len(items)))
	}
	for _, it := range items {
		if err := w.writeValue(elemType, it); err != nil {
			return err
		}
	}
	return nil
}

func toInt64(v any) int64 {
	switch x := v.(type) {
	case int:
		return int64(x)
	case int8:
		return int64(x)
	case int16:
		return int64(x)
	case int32:
		return int64(x)
	case int64:
		return x
	case uint32:
		return int64(x)
	case uint64:
		return int64(x)
	default:
		return 0
	}
}

// --- Compact Protocol Reader ---

type compactReader struct {
	data []byte
	pos  int
}

func ReadCompactReply(data []byte) (string, Struct, error) {
	r := &compactReader{data: data}
	pid, err := r.readByte()
	if err != nil {
		return "", nil, fmt.Errorf("thrift: read protocol id: %w", err)
	}
	if pid != compactProtocolID {
		return "", nil, fmt.Errorf("thrift: unexpected compact protocol id 0x%02x", pid)
	}
	verType, err := r.readByte()
	if err != nil {
		return "", nil, fmt.Errorf("thrift: read version/type: %w", err)
	}
	if verType&0x1f != compactVersion {
		return "", nil, fmt.Errorf("thrift: unexpected compact version %d", verType&0x1f)
	}
	msgType := (verType >> 5) & 0x07
	if _, err := r.readUvarint(); err != nil {
		return "", nil, fmt.Errorf("thrift: read seq: %w", err)
	}
	nameBytes, err := r.readBytes()
	if err != nil {
		return "", nil, fmt.Errorf("thrift: read method name: %w", err)
	}
	method := string(nameBytes)
	st, err := r.readStruct(0)
	if err != nil {
		return method, nil, err
	}
	if msgType == msgTypeException {
		return method, nil, &ApplicationException{
			Message: st.Str(1),
			Type:    st.I32(2),
		}
	}
	return method, st, nil
}

func ReadCompactStruct(data []byte) (Struct, error) {
	r := &compactReader{data: data}
	return r.readStruct(0)
}

func (r *compactReader) readByte() (byte, error) {
	if r.pos >= len(r.data) {
		return 0, errors.New("unexpected EOF")
	}
	b := r.data[r.pos]
	r.pos++
	return b, nil
}

func (r *compactReader) readUvarint() (uint64, error) {
	v, n := binary.Uvarint(r.data[r.pos:])
	if n <= 0 {
		return 0, errors.New("invalid varint")
	}
	r.pos += n
	return v, nil
}

func (r *compactReader) readBytes() ([]byte, error) {
	n, err := r.readUvarint()
	if err != nil {
		return nil, err
	}
	if n > uint64(len(r.data)-r.pos) {
		return nil, fmt.Errorf("length %d exceeds remaining %d bytes", n, len(r.data)-r.pos)
	}
	out := make([]byte, n)
	copy(out, r.data[r.pos:r.pos+int(n)])
	r.pos += int(n)
	return out, nil
}

func (r *compactReader) readStruct(depth int) (Struct, error) {
	if depth > maxNestingDepth {
		return nil, errors.New("thrift: max nesting depth exceeded")
	}
	out := make(Struct)
	var lastID int16
	for {
		hdr, err := r.readByte()
		if err != nil {
			return nil, err
		}
		if hdr == 0 {
			return out, nil
		}
		ct := hdr & 0x0f
		delta := int16(hdr >> 4)
		var fid int16
		if delta != 0 {
			fid = lastID + delta
		} else {
			zz, err := r.readUvarint()
			if err != nil {
				return nil, err
			}
			fid = int16(zigzagDecode32(uint32(zz)))
		}
		lastID = fid
		if ct == 1 {
			out[fid] = true
			continue
		}
		if ct == 2 {
			out[fid] = false
			continue
		}
		ft, err := ttypeFromCompact(ct)
		if err != nil {
			return nil, err
		}
		val, err := r.readValue(ft, depth+1)
		if err != nil {
			return nil, err
		}
		out[fid] = val
	}
}

func (r *compactReader) readValue(t Type, depth int) (any, error) {
	switch t {
	case TypeBool:
		b, err := r.readByte()
		if err != nil {
			return nil, err
		}
		return b != 0, nil
	case TypeByte:
		b, err := r.readByte()
		if err != nil {
			return nil, err
		}
		return int8(b), nil
	case TypeI16:
		v, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		return int16(zigzagDecode32(uint32(v))), nil
	case TypeI32:
		v, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		return zigzagDecode32(uint32(v)), nil
	case TypeI64:
		v, err := r.readUvarint()
		if err != nil {
			return nil, err
		}
		return zigzagDecode64(v), nil
	case TypeDouble:
		if r.pos+8 > len(r.data) {
			return nil, errors.New("unexpected EOF reading double")
		}
		bits := binary.LittleEndian.Uint64(r.data[r.pos : r.pos+8])
		r.pos += 8
		return math.Float64frombits(bits), nil
	case TypeString:
		return r.readBytes()
	case TypeStruct:
		return r.readStruct(depth)
	case TypeList, TypeSet:
		hdr, err := r.readByte()
		if err != nil {
			return nil, err
		}
		size := uint64(hdr >> 4)
		et, err := ttypeFromCompact(hdr & 0x0f)
		if err != nil {
			return nil, err
		}
		if size == 15 {
			size, err = r.readUvarint()
			if err != nil {
				return nil, err
			}
		}
		if size > uint64(len(r.data)-r.pos) {
			return nil, fmt.Errorf("collection size %d exceeds remaining bytes", size)
		}
		items := make([]any, 0, size)
		for range size {
			v, err := r.readValue(et, depth+1)
			if err != nil {
				return nil, err
			}
			items = append(items, v)
		}
		return items, nil
	case TypeMap:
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
			return nil, fmt.Errorf("map size %d exceeds remaining bytes", size)
		}
		entries := make([]MapEntry, 0, size)
		for range size {
			k, err := r.readValue(kt, depth+1)
			if err != nil {
				return nil, err
			}
			v, err := r.readValue(vt, depth+1)
			if err != nil {
				return nil, err
			}
			entries = append(entries, MapEntry{Key: k, Value: v})
		}
		return entries, nil
	default:
		return nil, fmt.Errorf("thrift: unsupported type %d", t)
	}
}

// --- Binary Protocol Writer & Reader (for /api/v3p/rs and /api/v3/TalkService.do) ---

type binaryWriter struct {
	buf bytes.Buffer
}

func WriteBinaryCall(method string, seqID int32, fields []Field) ([]byte, error) {
	var w binaryWriter
	_ = binary.Write(&w.buf, binary.BigEndian, uint32(binaryVersion1)|uint32(msgTypeCall))
	_ = binary.Write(&w.buf, binary.BigEndian, uint32(len(method)))
	w.buf.WriteString(method)
	_ = binary.Write(&w.buf, binary.BigEndian, seqID)
	if err := w.writeStruct(fields); err != nil {
		return nil, err
	}
	return w.buf.Bytes(), nil
}

func (w *binaryWriter) writeStruct(fields []Field) error {
	for _, f := range fields {
		if f.Value == nil {
			continue
		}
		w.buf.WriteByte(byte(f.Type))
		_ = binary.Write(&w.buf, binary.BigEndian, f.ID)
		if err := w.writeValue(f.Type, f.Value); err != nil {
			return fmt.Errorf("thrift: field %d: %w", f.ID, err)
		}
	}
	w.buf.WriteByte(0)
	return nil
}

func (w *binaryWriter) writeValue(t Type, v any) error {
	switch t {
	case TypeBool:
		b, ok := v.(bool)
		if !ok {
			return fmt.Errorf("expected bool, got %T", v)
		}
		if b {
			w.buf.WriteByte(1)
		} else {
			w.buf.WriteByte(0)
		}
	case TypeByte:
		w.buf.WriteByte(byte(toInt64(v)))
	case TypeI16:
		_ = binary.Write(&w.buf, binary.BigEndian, int16(toInt64(v)))
	case TypeI32:
		_ = binary.Write(&w.buf, binary.BigEndian, int32(toInt64(v)))
	case TypeI64:
		_ = binary.Write(&w.buf, binary.BigEndian, toInt64(v))
	case TypeDouble:
		f, ok := v.(float64)
		if !ok {
			return fmt.Errorf("expected float64, got %T", v)
		}
		_ = binary.Write(&w.buf, binary.BigEndian, math.Float64bits(f))
	case TypeString:
		switch x := v.(type) {
		case string:
			_ = binary.Write(&w.buf, binary.BigEndian, uint32(len(x)))
			w.buf.WriteString(x)
		case []byte:
			_ = binary.Write(&w.buf, binary.BigEndian, uint32(len(x)))
			w.buf.Write(x)
		default:
			return fmt.Errorf("expected string or []byte, got %T", v)
		}
	case TypeStruct:
		fields, ok := v.([]Field)
		if !ok {
			return fmt.Errorf("expected []Field, got %T", v)
		}
		return w.writeStruct(fields)
	case TypeList:
		l, ok := v.(List)
		if !ok {
			return fmt.Errorf("expected List, got %T", v)
		}
		w.buf.WriteByte(byte(l.ElemType))
		_ = binary.Write(&w.buf, binary.BigEndian, uint32(len(l.Items)))
		for _, it := range l.Items {
			if err := w.writeValue(l.ElemType, it); err != nil {
				return err
			}
		}
	case TypeSet:
		s, ok := v.(Set)
		if !ok {
			return fmt.Errorf("expected Set, got %T", v)
		}
		w.buf.WriteByte(byte(s.ElemType))
		_ = binary.Write(&w.buf, binary.BigEndian, uint32(len(s.Items)))
		for _, it := range s.Items {
			if err := w.writeValue(s.ElemType, it); err != nil {
				return err
			}
		}
	case TypeMap:
		m, ok := v.(Map)
		if !ok {
			return fmt.Errorf("expected Map, got %T", v)
		}
		w.buf.WriteByte(byte(m.KeyType))
		w.buf.WriteByte(byte(m.ValType))
		_ = binary.Write(&w.buf, binary.BigEndian, uint32(len(m.Entries)))
		for _, e := range m.Entries {
			if err := w.writeValue(m.KeyType, e.Key); err != nil {
				return err
			}
			if err := w.writeValue(m.ValType, e.Value); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unsupported type %d", t)
	}
	return nil
}

type binaryReader struct {
	data []byte
	pos  int
}

func ReadBinaryReply(data []byte) (string, Struct, error) {
	r := &binaryReader{data: data}
	sz, err := r.readI32()
	if err != nil {
		return "", nil, fmt.Errorf("thrift: read binary header: %w", err)
	}
	var msgType byte
	var method string
	if sz < 0 {
		if uint32(sz)&binaryVersionMask != binaryVersion1 {
			return "", nil, fmt.Errorf("thrift: bad binary version 0x%08x", uint32(sz))
		}
		msgType = byte(uint32(sz) & 0xff)
		nameBytes, err := r.readBytes()
		if err != nil {
			return "", nil, err
		}
		method = string(nameBytes)
		if _, err := r.readI32(); err != nil {
			return "", nil, err
		}
	} else {
		if int(sz) > len(r.data)-r.pos {
			return "", nil, errors.New("thrift: binary method name truncated")
		}
		method = string(r.data[r.pos : r.pos+int(sz)])
		r.pos += int(sz)
		msgType, err = r.readByte()
		if err != nil {
			return "", nil, err
		}
		if _, err := r.readI32(); err != nil {
			return "", nil, err
		}
	}
	st, err := r.readStruct(0)
	if err != nil {
		return method, nil, err
	}
	if msgType == msgTypeException {
		return method, nil, &ApplicationException{
			Message: st.Str(1),
			Type:    st.I32(2),
		}
	}
	return method, st, nil
}

func (r *binaryReader) readByte() (byte, error) {
	if r.pos >= len(r.data) {
		return 0, errors.New("unexpected EOF")
	}
	b := r.data[r.pos]
	r.pos++
	return b, nil
}

func (r *binaryReader) readI16() (int16, error) {
	if r.pos+2 > len(r.data) {
		return 0, errors.New("unexpected EOF")
	}
	v := int16(binary.BigEndian.Uint16(r.data[r.pos : r.pos+2]))
	r.pos += 2
	return v, nil
}

func (r *binaryReader) readI32() (int32, error) {
	if r.pos+4 > len(r.data) {
		return 0, errors.New("unexpected EOF")
	}
	v := int32(binary.BigEndian.Uint32(r.data[r.pos : r.pos+4]))
	r.pos += 4
	return v, nil
}

func (r *binaryReader) readI64() (int64, error) {
	if r.pos+8 > len(r.data) {
		return 0, errors.New("unexpected EOF")
	}
	v := int64(binary.BigEndian.Uint64(r.data[r.pos : r.pos+8]))
	r.pos += 8
	return v, nil
}

func (r *binaryReader) readBytes() ([]byte, error) {
	n, err := r.readI32()
	if err != nil {
		return nil, err
	}
	if n < 0 || int(n) > len(r.data)-r.pos {
		return nil, fmt.Errorf("invalid binary length %d", n)
	}
	out := make([]byte, n)
	copy(out, r.data[r.pos:r.pos+int(n)])
	r.pos += int(n)
	return out, nil
}

func (r *binaryReader) readStruct(depth int) (Struct, error) {
	if depth > maxNestingDepth {
		return nil, errors.New("thrift: max nesting depth exceeded")
	}
	out := make(Struct)
	for {
		ft, err := r.readByte()
		if err != nil {
			return nil, err
		}
		if Type(ft) == TypeStop {
			return out, nil
		}
		fid, err := r.readI16()
		if err != nil {
			return nil, err
		}
		val, err := r.readValue(Type(ft), depth+1)
		if err != nil {
			return nil, err
		}
		out[fid] = val
	}
}

func (r *binaryReader) readValue(t Type, depth int) (any, error) {
	switch t {
	case TypeBool:
		b, err := r.readByte()
		return b != 0, err
	case TypeByte:
		b, err := r.readByte()
		return int8(b), err
	case TypeI16:
		return r.readI16()
	case TypeI32:
		return r.readI32()
	case TypeI64:
		return r.readI64()
	case TypeDouble:
		v, err := r.readI64()
		return math.Float64frombits(uint64(v)), err
	case TypeString:
		return r.readBytes()
	case TypeStruct:
		return r.readStruct(depth)
	case TypeList, TypeSet:
		et, err := r.readByte()
		if err != nil {
			return nil, err
		}
		size, err := r.readI32()
		if err != nil {
			return nil, err
		}
		if size < 0 || int(size) > len(r.data)-r.pos {
			return nil, fmt.Errorf("invalid collection size %d", size)
		}
		items := make([]any, 0, size)
		for range size {
			v, err := r.readValue(Type(et), depth+1)
			if err != nil {
				return nil, err
			}
			items = append(items, v)
		}
		return items, nil
	case TypeMap:
		kt, err := r.readByte()
		if err != nil {
			return nil, err
		}
		vt, err := r.readByte()
		if err != nil {
			return nil, err
		}
		size, err := r.readI32()
		if err != nil {
			return nil, err
		}
		if size < 0 || int(size) > len(r.data)-r.pos {
			return nil, fmt.Errorf("invalid map size %d", size)
		}
		entries := make([]MapEntry, 0, size)
		for range size {
			k, err := r.readValue(Type(kt), depth+1)
			if err != nil {
				return nil, err
			}
			v, err := r.readValue(Type(vt), depth+1)
			if err != nil {
				return nil, err
			}
			entries = append(entries, MapEntry{Key: k, Value: v})
		}
		return entries, nil
	default:
		return nil, fmt.Errorf("thrift: unsupported binary type %d", t)
	}
}
