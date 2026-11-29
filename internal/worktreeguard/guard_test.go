package worktreeguard

import "testing"

func agent() Occupant { return Occupant{PID: 4242, Command: "claude", Agent: true} }
func shell() Occupant { return Occupant{PID: 4343, Command: "sleep"} }
func allOptions() Options {
	return Options{Force: true, IgnoreProtection: true, IgnoreOccupants: true, ConfirmIgnored: true}
}

func TestExternalAgentIsRefusedWithEveryConfirmation(t *testing.T) {
	s := Snapshot{Safe: true, GitSafe: true, Occupants: []Occupant{agent()}}
	ref := Check(s, allOptions())
	if ref == nil || ref.Code != CodeAgents || len(ref.Agents) != 1 || ref.Agents[0].PID != 4242 {
		t.Fatalf("外部 Agent 应无条件拒绝并点名：%+v", ref)
	}
}

func TestNormalOccupantNeedsIgnoreOccupants(t *testing.T) {
	s := Snapshot{Safe: true, GitSafe: true, Occupants: []Occupant{shell()}}
	// Force is the Git/ignored-files confirmation and must not authorize a
	// process.
	opts := allOptions()
	opts.IgnoreOccupants = false
	ref := Check(s, opts)
	if ref == nil || ref.Code != CodeOccupants || len(ref.Others) != 1 {
		t.Fatalf("普通进程需要单独的占用确认：%+v", ref)
	}
	if ref := Check(s, allOptions()); ref != nil {
		t.Fatalf("明确确认后不应拒绝：%+v", ref)
	}
}

func TestUnknownOccupantsNeedIgnoreOccupants(t *testing.T) {
	s := Snapshot{Safe: true, GitSafe: true, OccupantsUnknown: true}
	opts := allOptions()
	opts.IgnoreOccupants = false
	if ref := Check(s, opts); ref == nil || ref.Code != CodeOccupants || !ref.Unknown {
		t.Fatalf("未知占用不能当作没有进程：%+v", ref)
	}
	if ref := Check(s, allOptions()); ref != nil {
		t.Fatalf("明确确认后不应拒绝：%+v", ref)
	}
}

func TestCheckBusyRefusesEvenWhenTheTaskEnded(t *testing.T) {
	s := Snapshot{Safe: true, GitSafe: true, CheckBusy: true}
	if ref := Check(s, allOptions()); ref == nil || ref.Code != CodeCheck {
		t.Fatalf("排队/运行中的复核必须算任务在用：%+v", ref)
	}
}

func TestSetupAndErrorRefusals(t *testing.T) {
	cases := []struct {
		name string
		s    Snapshot
		want Code
	}{
		{name: "initializing", s: Snapshot{Initializing: true}, want: CodeSetup},
		{name: "setup unknown", s: Snapshot{Initializing: true, SetupUnknown: "状态未知"}, want: CodeSetupUnknown},
		{name: "status error", s: Snapshot{Error: "读取工作树状态失败"}, want: CodeError},
		{name: "protection error", s: Snapshot{ProtectionError: "读不到编辑器状态"}, want: CodeProtection},
		{name: "adopted", s: Snapshot{Adopted: true}, want: CodeAdopted},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.s.Safe, c.s.GitSafe = true, true
			if ref := Check(c.s, allOptions()); ref == nil || ref.Code != c.want {
				t.Fatalf("got %+v, want %s", ref, c.want)
			}
		})
	}
}

func TestChangedConfirmationRefuses(t *testing.T) {
	s := Snapshot{Safe: true, GitSafe: true, Head: "bbb", ExpectedHead: "aaa", Fingerprint: "new", ExpectedFingerprint: "old"}
	if ref := Check(s, allOptions()); ref == nil || ref.Code != CodeChanged {
		t.Fatalf("HEAD 变化应要求重新确认：%+v", ref)
	}
	s = Snapshot{Safe: true, GitSafe: true, Head: "aaa", ExpectedHead: "aaa", Fingerprint: "new", ExpectedFingerprint: "old"}
	if ref := Check(s, allOptions()); ref == nil || ref.Code != CodeChanged {
		t.Fatalf("指纹变化应要求重新确认：%+v", ref)
	}
}

func TestForceDoesNotCoverProtectionReasonsOrIgnoredFiles(t *testing.T) {
	opts := allOptions()
	opts.IgnoreProtection = false
	s := Snapshot{Safe: true, GitSafe: true, ProtectionReasons: []string{"未保存的编辑器改动"}}
	if ref := Check(s, opts); ref == nil || ref.Code != CodeProtectionReasons {
		t.Fatalf("非 Git 内容不由 --force 覆盖：%+v", ref)
	}
	// Ignored files are a Git-side loss: --force is their confirmation, while
	// a plain removal without it needs the explicit ignored acknowledgement.
	s = Snapshot{Safe: true, GitSafe: true, Ignored: 2}
	opts = allOptions()
	opts.Force, opts.ConfirmIgnored = false, false
	if ref := Check(s, opts); ref == nil || ref.Code != CodeIgnored {
		t.Fatalf("忽略文件需要明确确认：%+v", ref)
	}
	if ref := Check(s, allOptions()); ref != nil {
		t.Fatalf("--force 或确认后不应拒绝：%+v", ref)
	}
}

func TestForceRequiredWhenNotSafe(t *testing.T) {
	if ref := Check(Snapshot{}, Options{}); ref == nil || ref.Code != CodeForce {
		t.Fatalf("不安全的工作树需要强制确认：%+v", ref)
	}
	if ref := Check(Snapshot{}, allOptions()); ref != nil {
		t.Fatalf("全部确认后不应拒绝：%+v", ref)
	}
}
