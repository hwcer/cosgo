package phase

import "testing"

// 阶段推进与守卫判定:Sealed 在 Started 及之后恒真,关闭期注册同样必须被拒
func TestSealed(t *testing.T) {
	defer Set(Init)
	cases := []struct {
		p      Type
		sealed bool
	}{
		{Init, false},
		{Starting, false},
		{Started, true},
		{Stopping, true},
		{Stopped, true},
	}
	for _, c := range cases {
		Set(c.p)
		if got := Sealed(); got != c.sealed {
			t.Fatalf("phase=%v Sealed()=%v, want %v", c.p, got, c.sealed)
		}
		if !Is(c.p) {
			t.Fatalf("Is(%v) 应为真", c.p)
		}
	}
}

// 服务窗口:Serviceable 仅 Started;Available 到 Stopping 前为止;维护不影响两者。
// CompareAndSet 只在恰处 old 时推进——stop() 的发射守卫语义
func TestServiceWindowAndCAS(t *testing.T) {
	defer Set(Init)
	defer Maintain(false)

	for _, p := range []Type{Init, Starting, Started, Stopping, Stopped} {
		Set(p)
		if got := Serviceable(); got != (p == Started) {
			t.Fatalf("phase=%v Serviceable()=%v", p, got)
		}
		if got := Available(); got != (p < Stopping) {
			t.Fatalf("phase=%v Available()=%v", p, got)
		}
	}

	Maintain(true)
	if !Maintain() {
		t.Fatal("Maintain(true) 后应处于维护")
	}
	Set(Started)
	if !Serviceable() || !Available() {
		t.Fatal("维护不影响 Serviceable/Available——维护由调用侧叠加,这里只答窗口")
	}

	Set(Started)
	if !CompareAndSet(Started, Stopping) {
		t.Fatal("Started→Stopping 应迁移成功")
	}
	if CompareAndSet(Started, Stopping) {
		t.Fatal("双重 kill 第二次 CAS 应失败(不重发)")
	}
	if !Is(Stopping) {
		t.Fatal("应处于 Stopping")
	}
}

func TestString(t *testing.T) {
	if Started.String() != "Started" {
		t.Fatalf("Started.String()=%v", Started)
	}
	if s := Type(99).String(); s != "Phase(99)" {
		t.Fatalf("未知阶段应保留数值:%v", s)
	}
}
