package reportverify

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strconv"
	"unicode/utf8"
)

const maxTagDepth = 10000

// DataWireSHA256 返回原始 Data 线上字节的 SHA-256 小写十六进制。
func DataWireSHA256(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// DecodeDataTag 按规格 §2.4 把 msgpack 原始字节解成类型保真的标签树。
// 空字节返回 (nil, nil)，对应外层 JSON 的 null；非空字节必须恰好是一个完整值。
func DecodeDataTag(data []byte) (any, error) {
	if len(data) == 0 {
		return nil, nil
	}
	decoder := &tagDecoder{data: data}
	tag, err := decoder.decode(0)
	if err != nil {
		return nil, err
	}
	if decoder.pos != len(decoder.data) {
		return nil, fmt.Errorf("报告 Data 在完整 msgpack 值之后还有 %d 个尾随字节", len(decoder.data)-decoder.pos)
	}
	return tag, nil
}

type tagDecoder struct {
	data []byte
	pos  int
}

func (d *tagDecoder) remaining() int {
	return len(d.data) - d.pos
}

func (d *tagDecoder) readByte() (byte, error) {
	if d.pos >= len(d.data) {
		return 0, fmt.Errorf("报告 Data msgpack 在偏移 %d 处意外结束", d.pos)
	}
	b := d.data[d.pos]
	d.pos++
	return b, nil
}

func (d *tagDecoder) take(n uint64) ([]byte, error) {
	if n > uint64(d.remaining()) {
		return nil, fmt.Errorf("报告 Data msgpack 在偏移 %d 处声明长度 %d 超出剩余 %d 字节", d.pos, n, d.remaining())
	}
	start := d.pos
	d.pos += int(n)
	return d.data[start:d.pos], nil
}

func (d *tagDecoder) readUint16() (uint16, error) {
	raw, err := d.take(2)
	if err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint16(raw), nil
}

func (d *tagDecoder) readUint32() (uint32, error) {
	raw, err := d.take(4)
	if err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint32(raw), nil
}

func (d *tagDecoder) readUint64() (uint64, error) {
	raw, err := d.take(8)
	if err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint64(raw), nil
}

func (d *tagDecoder) decode(depth int) (any, error) {
	if depth > maxTagDepth {
		return nil, fmt.Errorf("报告 Data msgpack 嵌套超过 %d 层", maxTagDepth)
	}
	prefix, err := d.readByte()
	if err != nil {
		return nil, err
	}
	switch {
	case prefix <= 0x7f:
		return unsignedTag(uint64(prefix)), nil
	case prefix >= 0xe0:
		return signedTag(int64(int8(prefix))), nil
	case prefix >= 0x80 && prefix <= 0x8f:
		return d.decodeMap(uint64(prefix&0x0f), depth)
	case prefix >= 0x90 && prefix <= 0x9f:
		return d.decodeArray(uint64(prefix&0x0f), depth)
	case prefix >= 0xa0 && prefix <= 0xbf:
		return d.decodeStr(uint64(prefix & 0x1f))
	}
	switch prefix {
	case 0xc0:
		return map[string]any{"t": "nil"}, nil
	case 0xc1:
		return nil, fmt.Errorf("报告 Data msgpack 使用保留字节 0xc1（偏移 %d）", d.pos-1)
	case 0xc2:
		return map[string]any{"t": "bool", "v": false}, nil
	case 0xc3:
		return map[string]any{"t": "bool", "v": true}, nil
	case 0xc4:
		n, err := d.readByte()
		if err != nil {
			return nil, err
		}
		return d.decodeBin(uint64(n))
	case 0xc5:
		n, err := d.readUint16()
		if err != nil {
			return nil, err
		}
		return d.decodeBin(uint64(n))
	case 0xc6:
		n, err := d.readUint32()
		if err != nil {
			return nil, err
		}
		return d.decodeBin(uint64(n))
	case 0xc7:
		n, err := d.readByte()
		if err != nil {
			return nil, err
		}
		return d.decodeExt(uint64(n))
	case 0xc8:
		n, err := d.readUint16()
		if err != nil {
			return nil, err
		}
		return d.decodeExt(uint64(n))
	case 0xc9:
		n, err := d.readUint32()
		if err != nil {
			return nil, err
		}
		return d.decodeExt(uint64(n))
	case 0xca:
		raw, err := d.take(4)
		if err != nil {
			return nil, err
		}
		return map[string]any{"t": "f32", "v": fmt.Sprintf("0x%08x", binary.BigEndian.Uint32(raw))}, nil
	case 0xcb:
		raw, err := d.take(8)
		if err != nil {
			return nil, err
		}
		return map[string]any{"t": "f64", "v": fmt.Sprintf("0x%016x", binary.BigEndian.Uint64(raw))}, nil
	case 0xcc:
		n, err := d.readByte()
		if err != nil {
			return nil, err
		}
		return unsignedTag(uint64(n)), nil
	case 0xcd:
		n, err := d.readUint16()
		if err != nil {
			return nil, err
		}
		return unsignedTag(uint64(n)), nil
	case 0xce:
		n, err := d.readUint32()
		if err != nil {
			return nil, err
		}
		return unsignedTag(uint64(n)), nil
	case 0xcf:
		n, err := d.readUint64()
		if err != nil {
			return nil, err
		}
		return unsignedTag(n), nil
	case 0xd0:
		n, err := d.readByte()
		if err != nil {
			return nil, err
		}
		return signedTag(int64(int8(n))), nil
	case 0xd1:
		n, err := d.readUint16()
		if err != nil {
			return nil, err
		}
		return signedTag(int64(int16(n))), nil
	case 0xd2:
		n, err := d.readUint32()
		if err != nil {
			return nil, err
		}
		return signedTag(int64(int32(n))), nil
	case 0xd3:
		n, err := d.readUint64()
		if err != nil {
			return nil, err
		}
		return signedTag(int64(n)), nil
	case 0xd4:
		return d.decodeExt(1)
	case 0xd5:
		return d.decodeExt(2)
	case 0xd6:
		return d.decodeExt(4)
	case 0xd7:
		return d.decodeExt(8)
	case 0xd8:
		return d.decodeExt(16)
	case 0xd9:
		n, err := d.readByte()
		if err != nil {
			return nil, err
		}
		return d.decodeStr(uint64(n))
	case 0xda:
		n, err := d.readUint16()
		if err != nil {
			return nil, err
		}
		return d.decodeStr(uint64(n))
	case 0xdb:
		n, err := d.readUint32()
		if err != nil {
			return nil, err
		}
		return d.decodeStr(uint64(n))
	case 0xdc:
		n, err := d.readUint16()
		if err != nil {
			return nil, err
		}
		return d.decodeArray(uint64(n), depth)
	case 0xdd:
		n, err := d.readUint32()
		if err != nil {
			return nil, err
		}
		return d.decodeArray(uint64(n), depth)
	case 0xde:
		n, err := d.readUint16()
		if err != nil {
			return nil, err
		}
		return d.decodeMap(uint64(n), depth)
	case 0xdf:
		n, err := d.readUint32()
		if err != nil {
			return nil, err
		}
		return d.decodeMap(uint64(n), depth)
	default:
		return nil, fmt.Errorf("报告 Data msgpack 遇到未知类型字节 0x%02x（偏移 %d）", prefix, d.pos-1)
	}
}

func (d *tagDecoder) decodeStr(n uint64) (any, error) {
	raw, err := d.take(n)
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(raw) {
		return nil, fmt.Errorf("报告 Data 的 msgpack str 不是合法 UTF-8（偏移 %d）", d.pos-len(raw))
	}
	return map[string]any{"t": "str", "v": string(raw)}, nil
}

func (d *tagDecoder) decodeBin(n uint64) (any, error) {
	raw, err := d.take(n)
	if err != nil {
		return nil, err
	}
	return map[string]any{"t": "bin", "v": base64.RawURLEncoding.EncodeToString(raw)}, nil
}

func (d *tagDecoder) decodeExt(n uint64) (any, error) {
	typeByte, err := d.readByte()
	if err != nil {
		return nil, err
	}
	raw, err := d.take(n)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"t":    "ext",
		"type": int(int8(typeByte)),
		"v":    base64.RawURLEncoding.EncodeToString(raw),
	}, nil
}

func (d *tagDecoder) decodeArray(n uint64, depth int) (any, error) {
	if n > uint64(d.remaining()) {
		return nil, fmt.Errorf("报告 Data msgpack array 声明 %d 个元素，但剩余 %d 字节不足", n, d.remaining())
	}
	items := make([]any, 0, int(n))
	for i := uint64(0); i < n; i++ {
		item, err := d.decode(depth + 1)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return map[string]any{"t": "arr", "v": items}, nil
}

func (d *tagDecoder) decodeMap(n uint64, depth int) (any, error) {
	if n > uint64(d.remaining())/2 {
		return nil, fmt.Errorf("报告 Data msgpack map 声明 %d 个键值对，但剩余 %d 字节不足", n, d.remaining())
	}
	pairs := make([][2]any, 0, int(n))
	for i := uint64(0); i < n; i++ {
		key, err := d.decode(depth + 1)
		if err != nil {
			return nil, err
		}
		value, err := d.decode(depth + 1)
		if err != nil {
			return nil, err
		}
		pairs = append(pairs, [2]any{key, value})
	}
	return map[string]any{"t": "map", "v": pairs}, nil
}

func unsignedTag(v uint64) any {
	return map[string]any{"t": "int", "v": strconv.FormatUint(v, 10)}
}

func signedTag(v int64) any {
	return map[string]any{"t": "int", "v": strconv.FormatInt(v, 10)}
}
