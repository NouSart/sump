package reportsig

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/NouSart/sump/protocol/jcs"
)

func mustCanonical(t *testing.T, raw []byte) string {
	t.Helper()
	out, err := jcs.Canonicalize(raw)
	if err != nil {
		t.Fatalf("JCS 规范化失败: %v", err)
	}
	return string(out)
}

func tagJSON(t *testing.T, tag any) string {
	t.Helper()
	raw, err := json.Marshal(tag)
	if err != nil {
		t.Fatalf("标签树 JSON 编码失败: %v", err)
	}
	return mustCanonical(t, raw)
}

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	clean := strings.ReplaceAll(s, " ", "")
	raw, err := hex.DecodeString(clean)
	if err != nil {
		t.Fatalf("测试向量 hex 非法 %q: %v", s, err)
	}
	return raw
}

func TestDecodeDataTagTable(t *testing.T) {
	cases := []struct {
		name string
		wire string
		want string
	}{
		{"missing_or_empty", "", `null`},
		{"nil", "c0", `{"t":"nil"}`},
		{"bool_false", "c2", `{"t":"bool","v":false}`},
		{"bool_true", "c3", `{"t":"bool","v":true}`},
		{"int_zero", "00", `{"t":"int","v":"0"}`},
		{"int_positive_fixint_max", "7f", `{"t":"int","v":"127"}`},
		{"int_negative_fixint_min", "e0", `{"t":"int","v":"-32"}`},
		{"int_negative_fixint_minus_one", "ff", `{"t":"int","v":"-1"}`},
		{"uint8", "cc 80", `{"t":"int","v":"128"}`},
		{"uint16", "cd 01 00", `{"t":"int","v":"256"}`},
		{"uint32", "ce 00 01 00 00", `{"t":"int","v":"65536"}`},
		{"uint64_max", "cf ff ff ff ff ff ff ff ff", `{"t":"int","v":"18446744073709551615"}`},
		{"int8_min", "d0 80", `{"t":"int","v":"-128"}`},
		{"int16_min", "d1 80 00", `{"t":"int","v":"-32768"}`},
		{"int32_min", "d2 80 00 00 00", `{"t":"int","v":"-2147483648"}`},
		{"int64_min", "d3 80 00 00 00 00 00 00 00", `{"t":"int","v":"-9223372036854775808"}`},
		{"int64_max", "d3 7f ff ff ff ff ff ff ff", `{"t":"int","v":"9223372036854775807"}`},
		{"f32_negative_zero", "ca 80 00 00 00", `{"t":"f32","v":"0x80000000"}`},
		{"f32_nan_payload", "ca 7f c0 00 01", `{"t":"f32","v":"0x7fc00001"}`},
		{"f32_one", "ca 3f 80 00 00", `{"t":"f32","v":"0x3f800000"}`},
		{"f64_negative_zero", "cb 80 00 00 00 00 00 00 00", `{"t":"f64","v":"0x8000000000000000"}`},
		{"f64_nan_payload", "cb 7f f8 00 00 00 00 00 01", `{"t":"f64","v":"0x7ff8000000000001"}`},
		{"f64_positive_inf", "cb 7f f0 00 00 00 00 00 00", `{"t":"f64","v":"0x7ff0000000000000"}`},
		{"f64_one", "cb 3f f0 00 00 00 00 00 00", `{"t":"f64","v":"0x3ff0000000000000"}`},
		{"str_empty", "a0", `{"t":"str","v":""}`},
		{"str_fix", "a2 68 69", `{"t":"str","v":"hi"}`},
		{"str_unicode", "a3 e4 b8 ad", `{"t":"str","v":"中"}`},
		{"str_emoji", "a4 f0 9f 9a 80", `{"t":"str","v":"🚀"}`},
		{"str8", "d9 03 61 62 63", `{"t":"str","v":"abc"}`},
		{"str16", "da 00 03 61 62 63", `{"t":"str","v":"abc"}`},
		{"str32", "db 00 00 00 03 61 62 63", `{"t":"str","v":"abc"}`},
		{"bin8_empty", "c4 00", `{"t":"bin","v":""}`},
		{"bin8", "c4 03 00 ff 10", `{"t":"bin","v":"AP8Q"}`},
		{"bin8_url_alphabet", "c4 02 fb ff", `{"t":"bin","v":"-_8"}`},
		{"bin16", "c5 00 02 fb ff", `{"t":"bin","v":"-_8"}`},
		{"bin32", "c6 00 00 00 02 fb ff", `{"t":"bin","v":"-_8"}`},
		{"arr_fix_empty", "90", `{"t":"arr","v":[]}`},
		{"arr_fix_nested", "94 01 a1 61 c3 c0", `{"t":"arr","v":[{"t":"int","v":"1"},{"t":"str","v":"a"},{"t":"bool","v":true},{"t":"nil"}]}`},
		{"arr16", "dc 00 02 01 02", `{"t":"arr","v":[{"t":"int","v":"1"},{"t":"int","v":"2"}]}`},
		{"arr32", "dd 00 00 00 01 c3", `{"t":"arr","v":[{"t":"bool","v":true}]}`},
		{"map_fix_empty", "80", `{"t":"map","v":[]}`},
		{"map_fix", "81 a1 61 01", `{"t":"map","v":[[{"t":"str","v":"a"},{"t":"int","v":"1"}]]}`},
		{"map_int_key", "81 01 a1 61", `{"t":"map","v":[[{"t":"int","v":"1"},{"t":"str","v":"a"}]]}`},
		{"map_str_key_one", "81 a1 31 a1 61", `{"t":"map","v":[[{"t":"str","v":"1"},{"t":"str","v":"a"}]]}`},
		{"map_duplicate_keys", "82 a1 61 01 a1 61 02", `{"t":"map","v":[[{"t":"str","v":"a"},{"t":"int","v":"1"}],[{"t":"str","v":"a"},{"t":"int","v":"2"}]]}`},
		{"map_non_string_keys", "82 c0 01 c3 02", `{"t":"map","v":[[{"t":"nil"},{"t":"int","v":"1"}],[{"t":"bool","v":true},{"t":"int","v":"2"}]]}`},
		{"map16", "de 00 01 a1 61 c3", `{"t":"map","v":[[{"t":"str","v":"a"},{"t":"bool","v":true}]]}`},
		{"map32", "df 00 00 00 01 a1 61 c3", `{"t":"map","v":[[{"t":"str","v":"a"},{"t":"bool","v":true}]]}`},
		{"ext_fixext1_negative", "d4 ff 01", `{"t":"ext","type":-1,"v":"AQ"}`},
		{"ext_fixext2", "d5 05 00 ff", `{"t":"ext","type":5,"v":"AP8"}`},
		{"ext_fixext4", "d6 7f 00 01 02 03", `{"t":"ext","type":127,"v":"AAECAw"}`},
		{"ext_fixext8", "d7 01 00 01 02 03 04 05 06 07", `{"t":"ext","type":1,"v":"AAECAwQFBgc"}`},
		{"ext_ext8", "c7 02 7f 00 ff", `{"t":"ext","type":127,"v":"AP8"}`},
		{"ext_ext8_empty_negative_type", "c7 00 80", `{"t":"ext","type":-128,"v":""}`},
		{"ext_ext16", "c8 00 02 fe 00 ff", `{"t":"ext","type":-2,"v":"AP8"}`},
		{"ext_ext32", "c9 00 00 00 02 01 00 ff", `{"t":"ext","type":1,"v":"AP8"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wire := mustHex(t, tc.wire)
			before := append([]byte(nil), wire...)
			tag, err := DecodeDataTag(wire)
			if err != nil {
				t.Fatalf("DecodeDataTag(%x) 出错: %v", wire, err)
			}
			if got := tagJSON(t, tag); got != tc.want {
				t.Fatalf("DecodeDataTag(%x) 标签 = %s，期望 %s", wire, got, tc.want)
			}
			if !bytes.Equal(wire, before) {
				t.Fatalf("DecodeDataTag 改写了输入字节")
			}
			wantWire := sha256.Sum256(wire)
			if got := DataWireSHA256(wire); got != hex.EncodeToString(wantWire[:]) {
				t.Fatalf("DataWireSHA256(%x) = %s，期望 %x", wire, got, wantWire)
			}
		})
	}
}

func TestDecodeDataTagFixext16(t *testing.T) {
	payload := bytes.Repeat([]byte{0xab}, 16)
	wire := append([]byte{0xd8, 0x80}, payload...)
	tag, err := DecodeDataTag(wire)
	if err != nil {
		t.Fatalf("DecodeDataTag 出错: %v", err)
	}
	want := map[string]any{
		"t":    "ext",
		"type": -128,
		"v":    base64.RawURLEncoding.EncodeToString(payload),
	}
	if got, wantJSON := tagJSON(t, tag), tagJSON(t, want); got != wantJSON {
		t.Fatalf("fixext16 标签 = %s，期望 %s", got, wantJSON)
	}
}

func TestDecodeDataTagSameValueDifferentWire(t *testing.T) {
	tagFixint, err := DecodeDataTag([]byte{0x01})
	if err != nil {
		t.Fatal(err)
	}
	tagUint8, err := DecodeDataTag([]byte{0xcc, 0x01})
	if err != nil {
		t.Fatal(err)
	}
	if tagJSON(t, tagFixint) != tagJSON(t, tagUint8) {
		t.Fatalf("同一整数两种宽度应有相同标签树")
	}
	if DataWireSHA256([]byte{0x01}) == DataWireSHA256([]byte{0xcc, 0x01}) {
		t.Fatalf("同一整数两种宽度的线上字节哈希不应相同")
	}

	tagF32, err := DecodeDataTag(mustHex(t, "ca 3f 80 00 00"))
	if err != nil {
		t.Fatal(err)
	}
	tagF64, err := DecodeDataTag(mustHex(t, "cb 3f f0 00 00 00 00 00 00"))
	if err != nil {
		t.Fatal(err)
	}
	if tagJSON(t, tagF32) == tagJSON(t, tagF64) {
		t.Fatalf("float32 与 float64 的标签必须可区分")
	}
}

func TestDecodeDataTagRejectsMalformed(t *testing.T) {
	cases := []struct {
		name string
		wire string
	}{
		{"reserved_byte", "c1"},
		{"two_values", "01 02"},
		{"trailing_after_nil", "c0 00"},
		{"trailing_after_str", "a1 61 62"},
		{"truncated_fixstr", "a2 61"},
		{"truncated_str8", "d9 05 61 62"},
		{"truncated_str16_header", "da 00"},
		{"truncated_str16_body", "da 00 05 61"},
		{"truncated_str32_header", "db 00 00 00"},
		{"invalid_utf8_fixstr", "a1 ff"},
		{"invalid_utf8_str8", "d9 02 c3 28"},
		{"invalid_utf8_str16", "da 00 01 ff"},
		{"invalid_utf8_map_key", "81 a1 ff 01"},
		{"invalid_utf8_str32", "db 00 00 00 01 ff"},
		{"truncated_array", "91"},
		{"truncated_array16_header", "dc 00"},
		{"truncated_array16_body", "dc 00 02 01"},
		{"array32_huge_count", "dd ff ff ff ff"},
		{"array16_count_exceeds_bytes", "dc 00 03 01 02"},
		{"truncated_map_value", "81 01"},
		{"truncated_map16_header", "de 00"},
		{"truncated_map16_value", "de 00 01 01"},
		{"map32_huge_count", "df ff ff ff ff"},
		{"truncated_bin8_header", "c4"},
		{"truncated_bin8_body", "c4 03 00 01"},
		{"truncated_bin16_header", "c5 00"},
		{"truncated_bin16_body", "c5 00 02 00"},
		{"truncated_bin32_body", "c6 00 00 00 03 00"},
		{"truncated_ext8_missing_len", "c7"},
		{"truncated_ext8_missing_type", "c7 01"},
		{"truncated_ext8_missing_body", "c7 01 01"},
		{"truncated_ext16", "c8 00 01 01"},
		{"truncated_ext32", "c9 00 00 00 02 01 01"},
		{"truncated_fixext1_type", "d4"},
		{"truncated_fixext1_body", "d4 01"},
		{"truncated_fixext2_body", "d5 01 00"},
		{"truncated_fixext4_body", "d6 01 00 01"},
		{"truncated_fixext8_body", "d7 01 00 01 02"},
		{"truncated_fixext16_body", "d8 01 00 01"},
		{"truncated_float32", "ca 00 01"},
		{"truncated_float64", "cb 00 01 02"},
		{"truncated_uint8", "cc"},
		{"truncated_uint16", "cd 01"},
		{"truncated_uint32", "ce 01 02"},
		{"truncated_uint64", "cf 01 02 03"},
		{"truncated_int8", "d0"},
		{"truncated_int16", "d1 01"},
		{"truncated_int32", "d2 01 02"},
		{"truncated_int64", "d3 00"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tag, err := DecodeDataTag(mustHex(t, tc.wire))
			if err == nil {
				t.Fatalf("DecodeDataTag(%s) 应失败，实际得到 %s", tc.wire, tagJSON(t, tag))
			}
		})
	}
}

func TestDecodeDataTagRejectsExcessiveDepth(t *testing.T) {
	wire := append(bytes.Repeat([]byte{0x91}, maxTagDepth+1), 0xc0)
	if _, err := DecodeDataTag(wire); err == nil {
		t.Fatalf("超过 %d 层嵌套应失败", maxTagDepth)
	}
}

func TestDataWireSHA256KnownValues(t *testing.T) {
	wantEmpty := "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	if got := DataWireSHA256(nil); got != wantEmpty {
		t.Fatalf("空 Data 线上哈希 = %s，期望 %s", got, wantEmpty)
	}
}

func TestDecodeDataTagEmptyIsNull(t *testing.T) {
	for _, data := range [][]byte{nil, {}} {
		tag, err := DecodeDataTag(data)
		if err != nil || tag != nil {
			t.Fatalf("空 Data 应为 null 标签: tag=%v err=%v", tag, err)
		}
	}
	tag, err := DecodeDataTag([]byte{0xc0})
	if err != nil {
		t.Fatal(err)
	}
	if tagJSON(t, tag) != `{"t":"nil"}` {
		t.Fatalf("线上 msgpack nil 应保留为 nil 标签，实际 %s", tagJSON(t, tag))
	}
}
