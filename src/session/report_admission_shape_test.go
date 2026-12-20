package session

// 琛ユ姤褰㈢姸涓?Data 鏍￠獙鍏堜簬 unknown 瀹¤锛堣拷鍔?1 鍥炲綊锛夛細
// 宸叉巿鏉冭皟鐢ㄦ柟鐨勭暩褰㈣浇鑽凤紙绌?report_id / seq<=0 / 瓒呴暱 remote_item / 闈炴硶 Data锛?// 涓庨敊鎸囩汗鎴栧悕鍐岀己閽ュ彔鍔犳椂锛屽繀椤?invalid_argument 纭嫆锛堜笉鍙噸璇曘€侀浂涓氬姟鍐欏叆銆?// 涓嶅啓 report_admission_unknown銆佷笉鑰?(work,source) 閰嶉锛夛紱姝ｅ父 unknown 浠嶅啓瀹¤銆?
import (
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/protocol/reportsig"
	"github.com/NouSart/sump/spv2"
)

func admWaitRosterPubkey(t *testing.T, srv *Server, name, want string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		for _, card := range srv.Roster() {
			if card.Name == name && card.Pubkey == want {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("鍚嶅唽 %s 鍏挜鏈敹鏁涘埌鏈熸湜鍊?%q", name, want)
}

func admRequireAuditCounts(t *testing.T, env *t9Env, wantAudit, wantBuckets int) {
	t.Helper()
	if n := t9OneRowCount(t, env.st, `SELECT COUNT(*) FROM report_admission_unknown`); n != wantAudit {
		t.Fatalf("report_admission_unknown 琛屾暟=%d锛屾湡鏈?%d", n, wantAudit)
	}
	if n := t9OneRowCount(t, env.st, `SELECT COUNT(*) FROM report_admission_unknown_buckets`); n != wantBuckets {
		t.Fatalf("report_admission_unknown_buckets 琛屾暟=%d锛屾湡鏈?%d", n, wantBuckets)
	}
}

func TestAdmissionMalformedReportResultRejectedBeforeUnknownAudit(t *testing.T) {
	type malformed struct {
		name       string
		edit       func(p *protocol.AsyncResultPayload)
		wantReason string
	}
	cases := []malformed{
		{"empty_report_id", func(p *protocol.AsyncResultPayload) { p.ReportID = "" }, reportReasonReportShapeInvalid},
		{"report_seq_zero", func(p *protocol.AsyncResultPayload) { p.ReportSeq = 0 }, reportReasonReportShapeInvalid},
		{"report_seq_negative", func(p *protocol.AsyncResultPayload) { p.ReportSeq = -1 }, reportReasonReportShapeInvalid},
		{"remote_item_too_long", func(p *protocol.AsyncResultPayload) { p.ItemID = strings.Repeat("i", 513) }, ""},
		{"invalid_data", func(p *protocol.AsyncResultPayload) { p.Data = []byte{0xa1, 0xff} }, reportReasonReportDataMalformed},
	}
	for _, keyMode := range []string{"wrong_fingerprint", "missing_key"} {
		t.Run(keyMode, func(t *testing.T) {
			sc, env, fx := admStrictEnvForTest(t, "adm-f1s-rr-"+keyMode, "shell")
			conn := env.conn(t, "shell")
			unknownReason := reportReasonKeyChangedUnverifiable
			if keyMode == "missing_key" {
				sc.enrollIdentity("shell", "")
				admWaitRosterPubkey(t, env.srv, "shell", "")
				unknownReason = reportReasonKeyUnavailable
			}
			unknownSeed := "adm-f1s-unknown-rr-" + keyMode
			for _, tc := range cases {
				tc := tc
				t.Run(tc.name, func(t *testing.T) {
					p := protocol.AsyncResultPayload{
						ItemID: "item-1", Phase: "done", Text: "鐣稿舰杞借嵎涓嶅簲杩涘叆鏈煡瀹¤", Final: true,
						ReportID: "r-f1s-rr", ReportSeq: 1,
					}
					signed := t9SignResultAs(t, unknownSeed, fx.work, fx.call, "shell", reportsig.RoleOwnerTool, p)
					tc.edit(&signed)
					before := t9TakeSnapshot(t, env.st)
					_, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), signed))
					if !admExpectReject(t, err, spv2.CodeInvalidArgument, tc.wantReason, admBool(false)) {
						t.Fatalf("%s/%s: 鐣稿舰杞借嵎搴?invalid_argument 纭嫆锛屽疄闄?%v", keyMode, tc.name, err)
					}
					after := t9TakeSnapshot(t, env.st)
					t9RequireNoBusinessWrite(t, before, after)
					admRequireAuditCounts(t, env, 0, 0)
				})
			}
			t.Run("normal_unknown_still_audited", func(t *testing.T) {
				p := protocol.AsyncResultPayload{
					ItemID: "item-1", Phase: "done", Text: "姝ｅ父鏈煡鎸囩汗浠嶅簲瀹¤", Final: true,
					ReportID: "r-f1s-rr-unknown", ReportSeq: 1,
				}
				signed := t9SignResultAs(t, unknownSeed, fx.work, fx.call, "shell", reportsig.RoleOwnerTool, p)
				_, err := t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), signed))
				if !admExpectReject(t, err, spv2.CodeUnavailable, unknownReason, admBool(true)) {
					t.Fatalf("姝ｅ父 unknown 搴斿洖 unavailable(%s, retryable=true)锛屽疄闄?%v", unknownReason, err)
				}
				admRequireAuditCounts(t, env, 1, 1)
			})
		})
	}
}

func TestAdmissionMalformedStoreReportRejectedBeforeUnknownAudit(t *testing.T) {
	type malformed struct {
		name       string
		edit       func(p *protocol.StorePayload)
		wantReason string
	}
	cases := []malformed{
		{"empty_report_id", func(p *protocol.StorePayload) { p.Report.ReportID = "" }, reportReasonReportShapeInvalid},
		{"report_seq_zero", func(p *protocol.StorePayload) { p.Report.ReportSeq = 0 }, reportReasonReportShapeInvalid},
		{"report_seq_negative", func(p *protocol.StorePayload) { p.Report.ReportSeq = -1 }, reportReasonReportShapeInvalid},
		{"remote_item_too_long", func(p *protocol.StorePayload) { p.Report.RemoteItemID = strings.Repeat("r", 513) }, ""},
		{"invalid_data", func(p *protocol.StorePayload) { p.Report.Data = []byte{0xa1, 0xff} }, reportReasonReportDataMalformed},
	}
	for _, keyMode := range []string{"wrong_fingerprint", "missing_key"} {
		t.Run(keyMode, func(t *testing.T) {
			sc, env, fx := admStrictEnvForTest(t, "adm-f1s-st-"+keyMode, "shell")
			conn := env.conn(t, "shell")
			unknownReason := reportReasonKeyChangedUnverifiable
			if keyMode == "missing_key" {
				sc.enrollIdentity("shell", "")
				admWaitRosterPubkey(t, env.srv, "shell", "")
				unknownReason = reportReasonKeyUnavailable
			}
			unknownSeed := "adm-f1s-unknown-st-" + keyMode
			for _, tc := range cases {
				tc := tc
				t.Run(tc.name, func(t *testing.T) {
					base := t9CanonicalStoreReport(fx, "r-f1s-st", "鐣稿舰 store 涓嶅簲杩涘叆鏈煡瀹¤")
					signed := t9SignStoreAs(t, unknownSeed, base, "shell", reportsig.RoleOwnerTool)
					tc.edit(&signed)
					before := t9TakeSnapshot(t, env.st)
					_, err := t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), signed))
					if !admExpectReject(t, err, spv2.CodeInvalidArgument, tc.wantReason, admBool(false)) {
						t.Fatalf("%s/%s: 鐣稿舰杞借嵎搴?invalid_argument 纭嫆锛屽疄闄?%v", keyMode, tc.name, err)
					}
					after := t9TakeSnapshot(t, env.st)
					t9RequireNoBusinessWrite(t, before, after)
					admRequireAuditCounts(t, env, 0, 0)
				})
			}
			t.Run("normal_unknown_still_audited", func(t *testing.T) {
				base := t9CanonicalStoreReport(fx, "r-f1s-st-unknown", "姝ｅ父鏈煡鎸囩汗浠嶅簲瀹¤")
				signed := t9SignStoreAs(t, unknownSeed, base, "shell", reportsig.RoleOwnerTool)
				_, err := t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), signed))
				if !admExpectReject(t, err, spv2.CodeUnavailable, unknownReason, admBool(true)) {
					t.Fatalf("姝ｅ父 unknown 搴斿洖 unavailable(%s, retryable=true)锛屽疄闄?%v", unknownReason, err)
				}
				admRequireAuditCounts(t, env, 1, 1)
			})
		})
	}
}

func TestAdmissionOffInvalidDataRejectedBeforeWrite(t *testing.T) {
	for _, path := range []string{"report_result", "store_report"} {
		t.Run(path, func(t *testing.T) {
			env, fx := t9Fresh(t, t9ModeOff, "adm-f1s-off-"+path, "shell", "frontend")
			conn := env.conn(t, "shell")
			before := t9TakeSnapshot(t, env.st)
			var err error
			if path == "report_result" {
				p := protocol.AsyncResultPayload{
					ItemID: "item-1", Phase: "done", Text: "off 闈炴硶 Data 涓嶅緱鍏ヨ处", Final: true,
					ReportID: "r-f1s-off-rr", ReportSeq: 1, Data: []byte{0xa1, 0xff},
				}
				_, err = t9Send(t, conn, t9ReportResultFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), p))
			} else {
				p := t9CanonicalStoreReport(fx, "r-f1s-off-st", "off 闈炴硶 Data 涓嶅緱鍏ヨ处")
				p.Report.Data = []byte{0xa1, 0xff}
				_, err = t9Send(t, conn, t9StoreReportFrame(t, fx.work, fx.call, spv2.ServiceRef("shell"), p))
			}
			if !admExpectReject(t, err, spv2.CodeInvalidArgument, reportReasonReportDataMalformed, admBool(false)) {
				t.Fatalf("off 闈炴硶 Data 搴?invalid_argument(%s) 纭嫆锛屽疄闄?%v", reportReasonReportDataMalformed, err)
			}
			after := t9TakeSnapshot(t, env.st)
			t9RequireNoBusinessWrite(t, before, after)
			admRequireAuditCounts(t, env, 0, 0)
		})
	}
}
