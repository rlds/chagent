package cron

// 审计补充用例（2026-12 cron 专项）：纯函数 computeNextRun 的边界。
// 对应报告 CHA-103（未知 kind 静默返回 nil）与 CHA-116（every 计算）。
// 仅新增测试，不改生产代码。

import "testing"

// TestAuditCHA103UnknownScheduleKindReturnsNil 固化：未知 kind 不报错、只返回 nil
// （日志 warn），因此配置写错 kind 时任务永远不会被调度且无调用方可见错误。
func TestAuditCHA103UnknownScheduleKindReturnsNil(t *testing.T) {
	cs := &CronService{}
	if got := cs.computeNextRun(&CronSchedule{Kind: "bogus"}, 1000); got != nil {
		t.Fatalf("未知 kind 返回 %d, want nil（当前实现静默忽略）", *got)
	}
	if got := cs.computeNextRun(&CronSchedule{Kind: ""}, 1000); got != nil {
		t.Fatalf("空 kind 返回 %d, want nil", *got)
	}
}

// TestAuditCHA116ComputeNextRunEveryKind 固化 every/at 类型的下次运行时间边界。
func TestAuditCHA116ComputeNextRunEveryKind(t *testing.T) {
	cs := &CronService{}

	// EveryMS <= 0 或缺失 → nil（不会退化成 now）。
	zero, neg := int64(0), int64(-5)
	for _, every := range []*int64{nil, &zero, &neg} {
		if got := cs.computeNextRun(&CronSchedule{Kind: "every", EveryMS: every}, 1000); got != nil {
			t.Fatalf("every(EveryMS=%v) 返回 %d, want nil", every, *got)
		}
	}

	// 正常 every：now + interval。
	interval := int64(60000)
	got := cs.computeNextRun(&CronSchedule{Kind: "every", EveryMS: &interval}, 1000)
	if got == nil || *got != 61000 {
		t.Fatalf("every(60000) @1000 = %v, want 61000", got)
	}

	// at：过去的时间点返回 nil；未来的时间点原样返回。
	past, future := int64(500), int64(5000)
	if got := cs.computeNextRun(&CronSchedule{Kind: "at", AtMS: &past}, 1000); got != nil {
		t.Fatalf("at(过去) 返回 %d, want nil", *got)
	}
	if got := cs.computeNextRun(&CronSchedule{Kind: "at", AtMS: &future}, 1000); got == nil || *got != future {
		t.Fatalf("at(未来) = %v, want %d", got, future)
	}
}
