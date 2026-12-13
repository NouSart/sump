package server

// 正向结构门禁（第三步 M2 S5）：Server 不得持有按会话索引的跨请求状态。
//
// 与 step_run_test.go 的 assertNoStepState 分工：那条在每个单步用例里断言 Server 上
// 没有 map / chan / slice 字段（值类型结构体递归展开）；本条是独立的类型级门禁，额外
// 覆盖**指针字段**——指向「含 map / chan 字段的结构体」的指针同样是黑板的回潮通道
// （例如把旧 board 挂成 *boardTable 就能绕过只看字段 Kind 的检查）。递归一层即可：
// 只检查指针目标结构体的直接字段，不再深入。
//
// 豁免必须精确到类型并写明理由（statelessExemptPointers），不得整体放宽指针检查；
// TestStatelessGateExemptionIsPrecise 钉住豁免表只含服务骨架这一条、且它仍被 Server 嵌入。

import (
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/NouSart/sump/service"
)

// statelessExemptPointers 是精确豁免表：键 = 被豁免的指针类型，值 = 理由。
// 只豁免与请求无关的进程级基础设施；任何按会话索引的表都不得进这张表。
var statelessExemptPointers = map[reflect.Type]string{
	reflect.TypeOf((*service.Service)(nil)): "服务骨架：method 注册表 / 设置项 / 名册 / 出站连接池等" +
		"进程级基础设施（所有服务共用），不按会话 / work 索引；reasoner 的会话状态不在其中，" +
		"单步处理完不留任何与该会话相关的内存项",
}

// sessionStateFields 用反射遍历 typ 的全部字段（含未导出），返回违反无状态约束的字段路径：
//   - map / chan 类型的字段（按会话索引的内存表与通道的典型形状）；
//   - 指向「直接字段含 map / chan 的结构体」的指针字段（递归一层，豁免表除外）；
//   - 值类型结构体字段递归展开（cfg / 锁这类内嵌值）。
//
// 接口与 func 不展开：接口背后的实现（如 llm.Client 的 HTTP 客户端）不是 Server 的字段
// 形状，由各自包的测试守。slice 不在本门禁词表——assertNoStepState 已在每个单步用例里
// 一并禁止，这里不重复。
func sessionStateFields(typ reflect.Type) []string {
	var bad []string
	var walk func(t reflect.Type, path string)
	walk = func(t reflect.Type, path string) {
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			name := path + f.Name
			switch f.Type.Kind() {
			case reflect.Map, reflect.Chan:
				bad = append(bad, name+"（"+f.Type.String()+"）")
			case reflect.Struct:
				walk(f.Type, name+".")
			case reflect.Ptr:
				elem := f.Type.Elem()
				if elem.Kind() != reflect.Struct {
					continue
				}
				if _, exempt := statelessExemptPointers[f.Type]; exempt {
					continue
				}
				// 递归一层：只看指针目标结构体的直接字段。
				for j := 0; j < elem.NumField(); j++ {
					ef := elem.Field(j)
					if ef.Type.Kind() == reflect.Map || ef.Type.Kind() == reflect.Chan {
						bad = append(bad, name+"."+ef.Name+"（"+ef.Type.String()+"）")
					}
				}
			}
		}
	}
	walk(typ, "")
	return bad
}

// TestServerStatelessStructure 是门禁本体：Server 的类型形状必须无会话状态。
// 不需要起服务——黑板回潮是字段形状问题，类型级断言在编译后的任何实例上都成立。
func TestServerStatelessStructure(t *testing.T) {
	bad := sessionStateFields(reflect.TypeOf(Server{}))
	if len(bad) > 0 {
		t.Fatalf("Server 存在按会话索引的跨请求状态字段：%v —— 无状态单步不得持有会话内存项"+
			"（黑板 / 异步登记 / 停手表 / 会话信号量已删除，不得回潮；确属进程级基础设施的字段须在 statelessExemptPointers 精确豁免并写明理由）", bad)
	}
}

// TestStatelessGateCatchesRegressions 是门禁自身的变异自检：用合成结构证明每条规则
// 真的会红——「测试写完了」不等于「测试守得住」，把黑板改个形状挂回来必须被抓住。
func TestStatelessGateCatchesRegressions(t *testing.T) {
	type innerBoard struct{ tasks map[string]int }
	type innerKick struct{ kick chan struct{} }
	type cleanInner struct {
		name string
		n    int
	}

	cases := []struct {
		name string
		typ  reflect.Type
		want string // 期望命中的字段路径片段；空 = 不应命中
	}{
		{
			name: "直接 map 字段（旧 board 形状）",
			typ: reflect.TypeOf(struct {
				board map[string]int
			}{}),
			want: "board",
		},
		{
			name: "直接 chan 字段（旧 boardKick 形状）",
			typ: reflect.TypeOf(struct {
				kick chan struct{}
			}{}),
			want: "kick",
		},
		{
			name: "值类型结构体里藏 map（递归展开）",
			typ: reflect.TypeOf(struct {
				cfg struct{ jobs map[string]int }
			}{}),
			want: "cfg.jobs",
		},
		{
			name: "指针指向含 map 的结构体（绕过字段 Kind 检查的回潮通道）",
			typ: reflect.TypeOf(struct {
				table *innerBoard
			}{}),
			want: "table.tasks",
		},
		{
			name: "指针指向含 chan 的结构体",
			typ: reflect.TypeOf(struct {
				kicker *innerKick
			}{}),
			want: "kicker.kick",
		},
		{
			name: "合法形状不误伤：标量 / func / 接口 / 干净指针 / 锁",
			typ: reflect.TypeOf(struct {
				name  string
				n     int
				fn    func() error
				iface interface{ Read([]byte) (int, error) }
				p     *cleanInner
				mu    sync.Mutex
			}{}),
			want: "",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			bad := sessionStateFields(c.typ)
			if c.want == "" {
				if len(bad) != 0 {
					t.Fatalf("合法形状被误伤：%v", bad)
				}
				return
			}
			if len(bad) == 0 {
				t.Fatalf("门禁没有抓住 %s（类型 %s）——规则失效", c.name, c.typ)
			}
			found := false
			for _, b := range bad {
				if strings.Contains(b, c.want) {
					found = true
				}
			}
			if !found {
				t.Fatalf("命中路径里没有 %q：%v（失败信息要指得出是哪个字段）", c.want, bad)
			}
		})
	}
}

// TestStatelessGateExemptionIsPrecise 钉住豁免不扩大：表里只允许服务骨架这一条，
// 且它必须仍被 Server 嵌入（骨架不再嵌入时豁免就是过期条目，要删而不是留着）。
func TestStatelessGateExemptionIsPrecise(t *testing.T) {
	skeleton := reflect.TypeOf((*service.Service)(nil))
	if len(statelessExemptPointers) != 1 {
		t.Fatalf("豁免表只允许服务骨架一条（新增豁免须先说明为什么不是会话状态）：%v", statelessExemptPointers)
	}
	if reason, ok := statelessExemptPointers[skeleton]; !ok || reason == "" {
		t.Fatalf("豁免表必须恰好豁免 *service.Service 且写明理由：%v", statelessExemptPointers)
	}
	if _, ok := reflect.TypeOf(Server{}).FieldByName("Service"); !ok {
		t.Fatal("Server 不再嵌入 service.Service——豁免已过期，删掉而不是留着")
	}
}
