package spv2

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
)

func TestResponseContentTypeRoundTrip(t *testing.T) {
	const text = "第一行\n第二行"
	data := []byte{0, 255, 0, 13, 128}
	rawJSON, err := json.Marshal(wsEchoRequest{Text: text})
	if err != nil {
		t.Fatal(err)
	}
	rawMsgpack, err := EncodeBody(wsEchoRequest{Text: text})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		content string
		input   []byte
		output  any
	}{
		{ContentTypeJSON, rawJSON, wsEchoRequest{Text: text}},
		{ContentTypeMsgPack, rawMsgpack, wsEchoRequest{Text: text}},
		{ContentTypeText, []byte(text), text},
		{ContentTypeBinary, data, data},
	} {
		t.Run(tc.content, func(t *testing.T) {
			srv, url := wsStartServer(t, wsTestCard(wsTestMethod("single"), wsTestMethod("chunks")))
			echo := func(_ context.Context, c *Call) error {
				if c.Frame.ContentType != tc.content || !bytes.Equal(c.Frame.Body, tc.input) {
					return ErrCode(CodeInvalidArgument, "请求内容不一致", false, nil)
				}
				if c.Frame.Method == "single" {
					return c.Reply(tc.output)
				}
				if err := c.SendStream("s1", 1, false, tc.output, ""); err != nil {
					return err
				}
				return c.SendStream("s1", 2, true, tc.output, StatusOK)
			}
			srv.Handle("single", echo)
			srv.Handle("chunks", echo)
			conn := wsDialRaw(t, url)
			wsHandshake(t, conn)
			for _, method := range []string{"single", "chunks"} {
				f := wsCall(t, AgentRef("client"), method, tc.input)
				f.ContentType = tc.content
				wsWriteFrame(t, conn, f)
				count := 1
				if method == "chunks" {
					count = 2
				}
				for n := 1; n <= count; n++ {
					got := wsReadFrame(t, conn)
					if err := got.Validate(); err != nil {
						t.Fatal(err)
					}
					if got.Work != f.Work || got.ReplyTo != f.ID || got.ContentType != tc.content || got.Error != nil {
						t.Fatalf("%s 第 %d 帧头不符: %+v", method, n, got)
					}
					if count == 1 && got.Type != TypeReply || count == 2 && (got.Type != TypeStream || got.Stream.Seq != int64(n) || got.Stream.End != (n == count)) {
						t.Fatalf("%s 第 %d 帧的类型或结束标记不符", method, n)
					}
					if !bytes.Equal(got.Body, tc.input) {
						t.Errorf("%s 第 %d 帧收到 %x，预期 %x", method, n, got.Body, tc.input)
					}
					switch tc.content {
					case ContentTypeText:
						var value string
						if err := got.DecodeBody(&value); err != nil || value != text {
							t.Errorf("文本不一致: %q %v", value, err)
						}
					case ContentTypeBinary:
						var value []byte
						if err := got.DecodeBody(&value); err != nil || !bytes.Equal(value, data) {
							t.Errorf("字节不一致: %x %v", value, err)
						}
					default:
						var value wsEchoRequest
						if err := got.DecodeBody(&value); err != nil || value.Text != text {
							t.Errorf("结构体不一致: %+v %v", value, err)
						}
					}
				}
			}
		})
	}
}

func TestResponseBodyRepresentations(t *testing.T) {
	req := wsCall(t, AgentRef("client"), "echo", nil)
	req.ContentType = ContentTypeJSON
	raw := []byte("{\"ok\":true}")
	resp, err := NewReply(req, req.To, raw)
	if err != nil || !bytes.Equal(resp.Body, raw) {
		t.Fatalf("原始 JSON 被重复编码: %s %v", resp.Body, err)
	}
	if _, err := NewReply(req, req.To, []byte("unencoded")); err == nil {
		t.Fatal("未编码的字节不能声明为 JSON")
	}
	for _, ct := range []string{ContentTypeText, ContentTypeBinary} {
		req.ContentType = ct
		resp, err = NewReply(req, req.To, wsEchoRequest{Text: "a"})
		if err != nil {
			t.Fatal(err)
		}
		var got wsEchoRequest
		if err := resp.DecodeBody(&got); err != nil || got.Text != "a" {
			t.Errorf("结构化回复无法按声明的 %s 解码: %v", resp.ContentType, err)
		}
	}
}
