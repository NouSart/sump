package reportverify

import (
	"bytes"
	"encoding/hex"
	"reflect"
	"testing"
)

func TestDecodeDataTagRejectsMalformedWire(t *testing.T) {
	tooDeep := append(bytes.Repeat([]byte{0x91}, maxTagDepth+2), 0xc0)
	cases := []struct {
		name string
		wire []byte
	}{
		{"reserved_0xc1", []byte{0xc1}},
		{"trailing_after_fixint", []byte{0x01, 0x00}},
		{"trailing_after_map", []byte{0x80, 0xc0}},
		{"truncated_fixstr_body", []byte{0xa1}},
		{"truncated_str8_length", []byte{0xd9}},
		{"truncated_str8_body", []byte{0xd9, 0x02, 'a'}},
		{"truncated_str16_length", []byte{0xda, 0x00}},
		{"truncated_str16_body", []byte{0xda, 0x00, 0x02, 'a'}},
		{"truncated_str32_length", []byte{0xdb, 0x00, 0x00, 0x00}},
		{"truncated_str32_body", []byte{0xdb, 0x00, 0x00, 0x00, 0x02, 'a'}},
		{"truncated_bin8_length", []byte{0xc4}},
		{"truncated_bin8_body", []byte{0xc4, 0x02, 0x00}},
		{"truncated_bin16_length", []byte{0xc5, 0x00}},
		{"truncated_bin32_body", []byte{0xc6, 0x00, 0x00, 0x00, 0x02, 0x00}},
		{"truncated_ext8_length", []byte{0xc7}},
		{"truncated_ext8_type", []byte{0xc7, 0x01}},
		{"truncated_ext8_body", []byte{0xc7, 0x02, 0x01, 0xaa}},
		{"truncated_ext16_type", []byte{0xc8, 0x00, 0x01}},
		{"truncated_ext32_body", []byte{0xc9, 0x00, 0x00, 0x00, 0x02, 0x01, 0xaa}},
		{"truncated_fixext1_type", []byte{0xd4}},
		{"truncated_fixext1_body", []byte{0xd4, 0x01}},
		{"truncated_fixext4_body", []byte{0xd6, 0x01, 0x00, 0x00}},
		{"truncated_fixext16_body", []byte{0xd8, 0x00, 0x01}},
		{"truncated_uint8", []byte{0xcc}},
		{"truncated_uint16", []byte{0xcd, 0x01}},
		{"truncated_uint32", []byte{0xce, 0x01, 0x02, 0x03}},
		{"truncated_uint64", []byte{0xcf, 0x00, 0x00, 0x00, 0x00}},
		{"truncated_int8", []byte{0xd0}},
		{"truncated_int16", []byte{0xd1, 0x01}},
		{"truncated_int32", []byte{0xd2, 0x01, 0x02, 0x03}},
		{"truncated_int64", []byte{0xd3, 0x00, 0x00, 0x00, 0x00}},
		{"truncated_float32", []byte{0xca, 0x3f, 0x80}},
		{"truncated_float64", []byte{0xcb, 0x3f, 0xf0}},
		{"truncated_fixarray", []byte{0x92, 0x01}},
		{"truncated_fixmap_value", []byte{0x81, 0xa1, 'a'}},
		{"truncated_array16", []byte{0xdc, 0x00, 0x02, 0x01}},
		{"truncated_array32", []byte{0xdd, 0x00, 0x00, 0x00, 0x01}},
		{"truncated_map16_value", []byte{0xde, 0x00, 0x01, 0xa1, 'k'}},
		{"truncated_map32_value", []byte{0xdf, 0x00, 0x00, 0x00, 0x01, 0xa1, 'k'}},
		{"huge_array32_length", []byte{0xdd, 0xff, 0xff, 0xff, 0xff}},
		{"huge_map32_length", []byte{0xdf, 0xff, 0xff, 0xff, 0xff}},
		{"huge_bin32_length", []byte{0xc6, 0xff, 0xff, 0xff, 0xff}},
		{"huge_str32_length", []byte{0xdb, 0xff, 0xff, 0xff, 0xff}},
		{"invalid_utf8_fixstr", []byte{0xa1, 0xff}},
		{"invalid_utf8_str8", []byte{0xd9, 0x02, 0xc3, 0x28}},
		{"invalid_utf8_str16", []byte{0xda, 0x00, 0x01, 0x80}},
		{"invalid_utf8_str32", []byte{0xdb, 0x00, 0x00, 0x00, 0x01, 0xfe}},
		{"invalid_utf8_map_key", []byte{0x81, 0xa1, 0xff, 0xc0}},
		{"invalid_utf8_array_item", []byte{0x91, 0xa1, 0xed}},
		{"nested_beyond_depth_limit", tooDeep},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tag, err := DecodeDataTag(tc.wire)
			if err == nil {
				t.Fatalf("畸形 msgpack %x 应被拒绝，实际 tag=%#v", tc.wire, tag)
			}
			if tag != nil {
				t.Fatalf("拒绝时应返回 nil 标签，实际 %#v", tag)
			}
		})
	}
}

func TestDecodeDataTagAdditionalWireForms(t *testing.T) {
	strPayload := []byte{'a', 'b', 'c'}
	withPrefix := func(prefix []byte, payload []byte) []byte {
		return append(append([]byte(nil), prefix...), payload...)
	}
	cases := []struct {
		name string
		wire []byte
		want string
	}{
		{"str8", withPrefix([]byte{0xd9, 0x03}, strPayload), `{"t":"str","v":"abc"}`},
		{"str16", withPrefix([]byte{0xda, 0x00, 0x03}, strPayload), `{"t":"str","v":"abc"}`},
		{"str32", withPrefix([]byte{0xdb, 0x00, 0x00, 0x00, 0x03}, strPayload), `{"t":"str","v":"abc"}`},
		{"str16_unicode", []byte{0xda, 0x00, 0x03, 0xe4, 0xb8, 0xad}, `{"t":"str","v":"中"}`},
		{"bin8_zero_length", []byte{0xc4, 0x00}, `{"t":"bin","v":""}`},
		{"bin16", []byte{0xc5, 0x00, 0x02, 0x00, 0xff}, `{"t":"bin","v":"AP8"}`},
		{"bin32", []byte{0xc6, 0x00, 0x00, 0x00, 0x02, 0x00, 0xff}, `{"t":"bin","v":"AP8"}`},
		{"ext8_zero_length", []byte{0xc7, 0x00, 0x05}, `{"t":"ext","type":5,"v":""}`},
		{"ext8", []byte{0xc7, 0x01, 0xfe, 0x41}, `{"t":"ext","type":-2,"v":"QQ"}`},
		{"ext16", []byte{0xc8, 0x00, 0x01, 0xfe, 0x41}, `{"t":"ext","type":-2,"v":"QQ"}`},
		{"ext32", []byte{0xc9, 0x00, 0x00, 0x00, 0x01, 0x01, 0x41}, `{"t":"ext","type":1,"v":"QQ"}`},
		{"uint8", []byte{0xcc, 0xff}, `{"t":"int","v":"255"}`},
		{"uint16", []byte{0xcd, 0x01, 0x00}, `{"t":"int","v":"256"}`},
		{"uint32", []byte{0xce, 0x00, 0x01, 0x00, 0x00}, `{"t":"int","v":"65536"}`},
		{"int8_min", []byte{0xd0, 0x80}, `{"t":"int","v":"-128"}`},
		{"int16_min", []byte{0xd1, 0x80, 0x00}, `{"t":"int","v":"-32768"}`},
		{"int32_min", []byte{0xd2, 0x80, 0x00, 0x00, 0x00}, `{"t":"int","v":"-2147483648"}`},
		{"array16", []byte{0xdc, 0x00, 0x02, 0x01, 0xc0}, `{"t":"arr","v":[{"t":"int","v":"1"},{"t":"nil"}]}`},
		{"array32", []byte{0xdd, 0x00, 0x00, 0x00, 0x01, 0xc3}, `{"t":"arr","v":[{"t":"bool","v":true}]}`},
		{"map16", []byte{0xde, 0x00, 0x01, 0xa1, 'k', 0x01}, `{"t":"map","v":[[{"t":"str","v":"k"},{"t":"int","v":"1"}]]}`},
		{"map32", []byte{0xdf, 0x00, 0x00, 0x00, 0x01, 0xa1, 'k', 0xc2}, `{"t":"map","v":[[{"t":"str","v":"k"},{"t":"bool","v":false}]]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tag, err := DecodeDataTag(tc.wire)
			if err != nil {
				t.Fatalf("DecodeDataTag(%x) 失败: %v", tc.wire, err)
			}
			if got := string(tagCanonical(t, tag)); got != tc.want {
				t.Fatalf("标签 = %s，期望 %s", got, tc.want)
			}
		})
	}
}

func TestDecodeDataTagEmptyAndPreservesMapOrderAndDuplicates(t *testing.T) {
	for _, wire := range [][]byte{nil, {}} {
		tag, err := DecodeDataTag(wire)
		if err != nil || tag != nil {
			t.Fatalf("空 Data 应返回 (nil,nil)，实际 tag=%#v err=%v", tag, err)
		}
	}
	wire := mustHex(t, "82a16101a16102")
	tag, err := DecodeDataTag(wire)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"t":"map","v":[[{"t":"str","v":"a"},{"t":"int","v":"1"}],[{"t":"str","v":"a"},{"t":"int","v":"2"}]]}`
	if got := string(tagCanonical(t, tag)); got != want {
		t.Fatalf("重复键必须按线上原顺序保留: %s", got)
	}
	if !reflect.DeepEqual(mustHex(t, "82a16101a16102"), wire) {
		t.Fatal("测试输入不应被改写")
	}
	t.Logf("empty data wire sha256=%s", DataWireSHA256(nil))
}

func TestDecodeDataTagPreservesFloatBitsAndBigInts(t *testing.T) {
	cases := []struct {
		wire string
		want string
	}{
		{"ca80000000", `{"t":"f32","v":"0x80000000"}`},
		{"ca7fc00001", `{"t":"f32","v":"0x7fc00001"}`},
		{"cb8000000000000000", `{"t":"f64","v":"0x8000000000000000"}`},
		{"cb7ff8000000000001", `{"t":"f64","v":"0x7ff8000000000001"}`},
		{"cfffffffffffffffff", `{"t":"int","v":"18446744073709551615"}`},
		{"d38000000000000000", `{"t":"int","v":"-9223372036854775808"}`},
	}
	for _, tc := range cases {
		tag, err := DecodeDataTag(mustHex(t, tc.wire))
		if err != nil {
			t.Fatalf("wire %s: %v", tc.wire, err)
		}
		if got := string(tagCanonical(t, tag)); got != tc.want {
			t.Fatalf("wire %s 标签 = %s，期望 %s", tc.wire, got, tc.want)
		}
	}
}

func TestDataWireSHA256KnownVectors(t *testing.T) {
	if got := DataWireSHA256(nil); got != "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855" {
		t.Fatalf("空 Data 哈希 = %s", got)
	}
	wire := mustHex(t, "c0")
	if got := DataWireSHA256(wire); got != "e4ff5e7d7a7f08e9800a3e25cb774533cb20040df30b6ba10f956f9acd0eb3f7" {
		t.Fatalf("msgpack nil 哈希 = %s", got)
	}
	if hex.EncodeToString(wire) != "c0" {
		t.Fatal("测试向量异常")
	}
}
