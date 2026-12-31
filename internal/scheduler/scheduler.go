// SPDX-FileCopyrightText: 2026 yreidev 与贡献者（见 NOTICE）
// SPDX-License-Identifier: AGPL-3.0-only
// 复制或改写本文件须保留以上声明，并按 NOTICE 的署名条款注明出处：https://github.com/linguo2625469/workbuddy2api-panel

// Package scheduler 定时任务：签到 / 活跃上报 / 猫猫旅行 / token keepalive 四类独立排程。
// 签到成功后重新查余额，余额 > 0 的冷却账号自动解冻。
package scheduler

import (
	"context"
	"errors"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
	"github.com/linguo2625469/workbuddy2api-panel/internal/logfmt"
	"github.com/linguo2625469/workbuddy2api-panel/internal/notify"
	"github.com/linguo2625469/workbuddy2api-panel/internal/pool"
	"github.com/linguo2625469/workbuddy2api-panel/internal/upstream"
)

// Config 调度器依赖。
//
// 任务开关用「禁用」命名而非「启用」：零值 Config 即四类任务都启用（hours 回落默认），
// 与引入开关前的行为逐字一致（老调用方/老测试无需改动）。
type Config struct {
	Pool           *pool.Pool
	Upstream       *upstream.Client
	CheckinHours   []int // 默认 [9, 21]
	TravelHours    []int // 默认 [9,21]：一趟派出 + 一趟领奖闭环
	ActivityHours  []int // 默认 [10]
	KeepaliveHours []int // 默认 [22]
	BlackcatHours  []int // 默认 [23]：夜猫子（23:00–08:00 计数窗口）
	GrowthHours    []int // 默认 [1]：成长任务队列（Sequential 族每日零点解锁一环，
	// 01:00 自动扫描+执行；避开零点整防解锁竞态）
	ReportHours []int // 默认 [8]：积分到期日报（每天早上一条通知，见 report.go）

	// ExpiringSoonWindow 快过期积分窗口：签到/余额刷新查余额时，把到期时间
	// <= now+window 的套餐余额标记为"快过期"（pool 据此做最早到期优先，见
	// entry.creditsEarliestExpiry）。<=0 时不做路由门槛；展示仍使用完整逐包数据。
	ExpiringSoonWindow time.Duration

	// CheckinDisabled 显式关闭签到排程（对应 config 的 schedule.checkin_enabled=false）。
	// 禁用后不再有任何签到时点。旅行不再搭签到便车（已剥离为独立排程）。
	CheckinDisabled bool
	// TravelDisabled 显式关闭猫猫旅行排程（schedule.travel_enabled=false）。
	TravelDisabled bool
	// ActivityDisabled 显式关闭活跃上报排程（schedule.activity_enabled=false）。
	ActivityDisabled bool
	// KeepaliveDisabled 显式关闭 token 保活排程（schedule.keepalive_enabled=false）。
	KeepaliveDisabled bool
	// BlackcatDisabled 显式关闭夜猫子排程（schedule.blackcat_enabled=false）。
	BlackcatDisabled bool
	// GrowthDisabled 显式关闭成长任务自动排程（schedule.growth_enabled=false）。
	GrowthDisabled bool
	// ReportDisabled 显式关闭积分到期日报（schedule.report_enabled=false）。日报只读
	// 池内快照发通知，不碰上游；关掉就是不再每天推这一条。
	ReportDisabled bool

	// IncludeDisabledInTasks 让「保号类」四任务（签到 / 活跃上报 / token 保活 / 余额刷新）
	// 对已禁用（disabled）的账号也执行（schedule.include_disabled_in_tasks）。
	// 缺省 false = 保持「禁用的跳过」既有语义；打开后禁用号照常签到保号，但**仍不参与
	// 选号**——pool.pick 侧的 disabled 过滤与本开关无关。
	IncludeDisabledInTasks bool

	// AccountGap 批量任务（签到 / 保活）里账号之间的间隔。上游对同一出口的维护类
	// 接口有频率限制：整点把整池号连着打，排在前面的会吃 429（实测 6 个号 7 秒内
	// 连打，第 2 个就被拒；同一轮里前一个、后一个都正常，说明是连发太快而非某个号
	// 坏了）。串行加一点间隔即可错峰。0 = 不间隔（测试默认，避免拖慢用例）。
	AccountGap time.Duration

	// GrowthHook 成长任务队列执行回调（panel.RunGrowthQueueOnce：扫描全部账号
	// 待办并执行，与面板「执行全部待办」按钮同管线）。调度器只管时点不管实现——
	// panel 在 scheduler 之后构造，用 SetGrowthHook 事后挂载；nil 时到点跳过。
	GrowthHook func()

	// TaskSweepHook 任务补领清扫回调（panel.RunTaskSweepOnce：把「已达标未领」
	// 的任务奖励领掉，不跑任何行为链路）。与 GrowthHook 同款延迟挂载；nil 时
	// ticker 到点跳过。见 issue #174：成长队列与「一键完成」都不负责这条补领链路。
	TaskSweepHook func()
}

// Scheduler 调度器。
type Scheduler struct {
	cfg Config

	// mu/adoptTried 领养当日失败记录：uid → 自然日（CST）。门槛未达的账号当日不再重试，
	// 避免同日多趟对上游重试轰炸；进程重启即清零（无需持久化）。
	mu         sync.Mutex
	adoptTried map[string]string

	// schedMu 保护排程参数（时点/开关）；Reconfigure 可在运行期热改（面板保存配置时调用）。
	// rearmSchedule/rearmBalance/rearmSweep 是「排程已变，立即重算」通知：Run 与
	// 各周期循环各自消费，分别用独立 channel（同 channel 被多个 select 消费会丢信号）。
	schedMu       sync.Mutex
	rearmSchedule chan struct{}
	rearmBalance  chan struct{}
	rearmSweep    chan struct{}

	// balanceInterval 余额刷新间隔（纳秒，0=暂停）。atomic 读写：执行循环每轮读当前值，
	// SetBalanceInterval 可任意时刻热改（面板保存配置）。
	balanceInterval atomic.Int64

	// sweepInterval 任务补领清扫间隔（纳秒，0=暂停）。语义同 balanceInterval：
	// SetTaskSweepInterval 可热改（面板保存配置后下一轮生效）。
	sweepInterval atomic.Int64

	// lastBalanceRefresh 最近一次后台余额刷新的完成时刻（Unix 纳秒，0=尚未跑过）。
	// 供面板「到期提醒」标注数据年龄：卡片展示的是这份快照，必须让年龄可读，
	// 否则界面 5 秒轮询会让人误以为数据也是 5 秒级新鲜。
	lastBalanceRefresh atomic.Int64

	// notifier 告警出口（nil = 未配置）。异步投递，绝不阻塞排程主链路。
	notifier *notify.Notifier
	// 会话上报与心跳（session_heartbeat.go）：登录后发 sessions/report + 首次 heartbeat，
	// 之后按周期发 sessions/heartbeat（尊重服务端 next_heartbeat_seconds）；刷新被拒后只读探测 sessions/status。
	sessionHeartbeatInterval atomic.Int64
	rearmSessionHeartbeat    chan struct{}
	sessionLoginCh           chan *auth.Auth
	sessionCtxMu             sync.Mutex
	sessionCtx               context.Context
	statusProbeMu            sync.Mutex
	statusProbeAt            map[string]time.Time
	lowRefreshMu             sync.Mutex
	lowRefreshInFlight       map[string]bool

	// 测活（liveness.go）：livenessFn 由 main 在 server 建好后接上；livenessInterval 定时测活间隔
	// （纳秒，0=暂停），rearmLiveness 是它的重算通知；livenessRunning 保证全部测活和定时测活同时只跑一批。
	livenessMu       sync.Mutex
	livenessFn       LivenessFunc
	livenessInterval atomic.Int64
	rearmLiveness    chan struct{}
	livenessRunning  atomic.Bool
}

// SetNotifier 注入告警出口（main 装配时调用一次；nil = 关闭）。
func (s *Scheduler) SetNotifier(n *notify.Notifier) {
	s.notifier = n
}

// New 构建。
func New(cfg Config) *Scheduler {
	if len(cfg.CheckinHours) == 0 {
		cfg.CheckinHours = []int{9, 21}
	}
	if len(cfg.TravelHours) == 0 {
		cfg.TravelHours = []int{9, 21}
	}
	if len(cfg.ActivityHours) == 0 {
		cfg.ActivityHours = []int{10}
	}
	if len(cfg.KeepaliveHours) == 0 {
		cfg.KeepaliveHours = []int{22}
	}
	if len(cfg.BlackcatHours) == 0 {
		cfg.BlackcatHours = []int{23}
	}
	return &Scheduler{
		cfg:                   cfg,
		adoptTried:            make(map[string]string),
		rearmSchedule:         make(chan struct{}, 1),
		rearmBalance:          make(chan struct{}, 1),
		rearmSweep:            make(chan struct{}, 1),
		rearmLiveness:         make(chan struct{}, 1),
		rearmSessionHeartbeat: make(chan struct{}, 1),
		sessionLoginCh:        make(chan *auth.Auth, 64),
	}
}

// ExpiringSoonWindow 返回当前快过期路由窗口（读取时与热配置写在 schedMu 下同步）。
func (s *Scheduler) ExpiringSoonWindow() time.Duration {
	s.schedMu.Lock()
	defer s.schedMu.Unlock()
	return s.cfg.ExpiringSoonWindow
}

// SetExpiringSoonWindow 热更新快过期路由窗口。窗口变化时清空池内旧快照，避免在下一轮
// 余额刷新覆盖前，继续用旧窗口得出的最早到期顺序选号。
func (s *Scheduler) SetExpiringSoonWindow(d time.Duration) {
	if d < 0 {
		d = 0
	}
	s.schedMu.Lock()
	changed := s.cfg.ExpiringSoonWindow != d
	s.cfg.ExpiringSoonWindow = d
	poolRef := s.cfg.Pool
	s.schedMu.Unlock()
	if changed && poolRef != nil {
		poolRef.ClearExpiringSnapshots()
	}
}

// Reconfigure 热更新排程参数（面板保存配置后调用）：改时点/开关并通知运行中的循环重算。
// 空 hours 视为「未配置」保留原值（与 config.normalize 的回落语义一致）。
// SetGrowthHook 挂载/替换成长任务队列回调（panel 构造晚于 scheduler，事后接线）。
func (s *Scheduler) SetGrowthHook(fn func()) {
	s.schedMu.Lock()
	s.cfg.GrowthHook = fn
	s.schedMu.Unlock()
}

// includeDisabledInTasks 返回保号类任务是否应覆盖禁用账号（配置快照，供循环开头取一次）。
func (s *Scheduler) includeDisabledInTasks() bool {
	s.schedMu.Lock()
	defer s.schedMu.Unlock()
	return s.cfg.IncludeDisabledInTasks
}

// SetIncludeDisabledInTasks 热更新「保号类任务是否覆盖禁用账号」
// （schedule.include_disabled_in_tasks）。
// 用独立 setter 而非并入 Reconfigure：后者已有 12 个位置参数，继续追加会让调用点难以
// 校对；本开关语义独立（只影响账号过滤，不影响时点），单独设值更清晰。
func (s *Scheduler) SetIncludeDisabledInTasks(v bool) {
	s.schedMu.Lock()
	s.cfg.IncludeDisabledInTasks = v
	s.schedMu.Unlock()
}

// sleepAccountGap 在批量任务的账号间等待；本地未实现可配置节流，直接按 fallback。
func (s *Scheduler) sleepAccountGap(ctx context.Context, fallback time.Duration) bool {
	return sleepCtx(ctx, fallback)
}

// periodicWait 周期任务的本轮等待时长；本地未实现随机抖动，直接返回间隔。
func (s *Scheduler) periodicWait(interval time.Duration) time.Duration {
	return interval
}

func (s *Scheduler) Reconfigure(checkinHours, travelHours, activityHours, keepaliveHours, blackcatHours, growthHours []int,
	checkinDisabled, travelDisabled, activityDisabled, keepaliveDisabled, blackcatDisabled, growthDisabled bool) {
	s.schedMu.Lock()
	if len(checkinHours) > 0 {
		s.cfg.CheckinHours = checkinHours
	}
	if len(travelHours) > 0 {
		s.cfg.TravelHours = travelHours
	}
	if len(activityHours) > 0 {
		s.cfg.ActivityHours = activityHours
	}
	if len(keepaliveHours) > 0 {
		s.cfg.KeepaliveHours = keepaliveHours
	}
	if len(blackcatHours) > 0 {
		s.cfg.BlackcatHours = blackcatHours
	}
	if len(growthHours) > 0 {
		s.cfg.GrowthHours = growthHours
	}
	s.cfg.CheckinDisabled = checkinDisabled
	s.cfg.TravelDisabled = travelDisabled
	s.cfg.ActivityDisabled = activityDisabled
	s.cfg.KeepaliveDisabled = keepaliveDisabled
	s.cfg.BlackcatDisabled = blackcatDisabled
	s.cfg.GrowthDisabled = growthDisabled
	s.schedMu.Unlock()
	poke(s.rearmSchedule)
	poke(s.rearmBalance)
}

// SetReportSchedule 热改积分到期日报的时点与开关（面板保存配置后调用）。
// 单独一个方法而不并进 Reconfigure：它的参数表已经够长，日报也只跟这两个值有关。
func (s *Scheduler) SetReportSchedule(hours []int, disabled bool) {
	s.schedMu.Lock()
	if len(hours) > 0 {
		s.cfg.ReportHours = hours
	}
	s.cfg.ReportDisabled = disabled
	s.schedMu.Unlock()
	poke(s.rearmSchedule)
}

// poke 非阻塞发一次唤醒信号（已有待处理信号则忽略，语义等价）。
func poke(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// nextFire 返回 now 之后最近的一个整点触发时间；hours 为本地小时（0-23）。
func nextFire(now time.Time, hours []int) time.Time {
	var earliest time.Time
	for _, h := range hours {
		t := time.Date(now.Year(), now.Month(), now.Day(), h, 0, 0, 0, now.Location())
		if !t.After(now) {
			t = t.Add(24 * time.Hour)
		}
		if earliest.IsZero() || t.Before(earliest) {
			earliest = t
		}
	}
	return earliest
}

// taskKind 调度任务类型。
type taskKind int

const (
	taskCheckin taskKind = iota
	taskTravel
	taskActivity
	taskKeepalive
	taskBlackcat
	taskGrowth
	taskReport
)

// nextWake 返回 now 之后最近的唤醒时刻，以及该时刻需要执行的全部任务。
// 多类任务若配到同一小时（如签到与旅行都含 9），该时刻多类任务需一并执行。
// 已显式禁用的任务不进候选（nextFire 对其零值返回零时间，nextWake 再跳过零时点）。
// 排程参数在 schedMu 下快照，与 Reconfigure 的并发写隔离。
func (s *Scheduler) nextWake(now time.Time) (time.Time, []taskKind) {
	s.schedMu.Lock()
	checkinHours, keepaliveHours, blackcatHours := s.cfg.CheckinHours, s.cfg.KeepaliveHours, s.cfg.BlackcatHours
	travelHours, activityHours := s.cfg.TravelHours, s.cfg.ActivityHours
	checkinOff, keepaliveOff, blackcatOff := s.cfg.CheckinDisabled, s.cfg.KeepaliveDisabled, s.cfg.BlackcatDisabled
	growthHours, growthOff := s.cfg.GrowthHours, s.cfg.GrowthDisabled
	reportHours, reportOff := s.cfg.ReportHours, s.cfg.ReportDisabled
	travelOff, activityOff := s.cfg.TravelDisabled, s.cfg.ActivityDisabled
	s.schedMu.Unlock()

	type slot struct {
		at   time.Time
		kind taskKind
	}
	var slots []slot
	if !checkinOff {
		slots = append(slots, slot{nextFire(now, checkinHours), taskCheckin})
	}
	if !travelOff {
		slots = append(slots, slot{nextFire(now, travelHours), taskTravel})
	}
	if !activityOff {
		slots = append(slots, slot{nextFire(now, activityHours), taskActivity})
	}
	if !keepaliveOff {
		slots = append(slots, slot{nextFire(now, keepaliveHours), taskKeepalive})
	}
	if !blackcatOff {
		slots = append(slots, slot{nextFire(now, blackcatHours), taskBlackcat})
	}
	if !growthOff {
		slots = append(slots, slot{nextFire(now, growthHours), taskGrowth})
	}
	if !reportOff {
		slots = append(slots, slot{nextFire(now, reportHours), taskReport})
	}
	var earliest time.Time
	for _, sl := range slots {
		if sl.at.IsZero() {
			continue
		}
		if earliest.IsZero() || sl.at.Before(earliest) {
			earliest = sl.at
		}
	}
	if earliest.IsZero() {
		return time.Time{}, nil
	}
	var kinds []taskKind
	for _, sl := range slots {
		if !sl.at.IsZero() && sl.at.Equal(earliest) {
			kinds = append(kinds, sl.kind)
		}
	}
	return earliest, kinds
}

// wakeupGraceDelay 迟到唤醒补跑的派发前网络宽限：Windows Modern Standby exit 后
// 网络栈/DNS 1-2s 才恢复（issue #152 实测 dial tcp lookup no such host 与
// Kernel-Power 507 standby exit ≤1s 重合），宽限 5s 覆盖 90%+ 唤醒场景。
// 只对迟到补跑生效（准点触发零延迟），零配置。测试可缩短（与
// travelAccountDelay「测试可置 0」同口径）。
var wakeupGraceDelay = 5 * time.Second

// wakeupLateThreshold 迟到判定阈值：now 晚于槽位计划时刻超过 1s 才算迟到补跑。
// 毫秒级抖动（timer 正常触发的偏移量级）不算，避免准点触发被误宽限。
const wakeupLateThreshold = 1 * time.Second

// awaitWakeupGrace 迟到唤醒补跑派发前的网络宽限：槽位时刻已过点超过阈值
// （机器刚从睡眠唤醒）时先等满 wakeupGraceDelay 让网络栈/DNS 就绪再派发。
// 准点/阈值内抖动零延迟直接放行。ctx 取消立即返回 false（优雅停机不等宽限
// 睡满，本批放弃，下轮 nextWake 照旧从"现在"起算）。返回是否继续派发。
func awaitWakeupGrace(ctx context.Context, planned time.Time) bool {
	if late := time.Since(planned); late <= wakeupLateThreshold {
		return ctx.Err() == nil // 准点触发：零延迟放行
	}
	log.Printf("wakeup grace %s: late catch-up for slot %s", wakeupGraceDelay, planned.Format("15:04"))
	return sleepCtx(ctx, wakeupGraceDelay)
}

// wallclockCheckStep 墙钟校验段长：等待槽位时单次 timer 的最大时长，每段醒来用
// 墙钟重判是否到点。值是「时点精度」与「空闲唤醒频率」的折中——60s 段内时点
// 偏差上限 60s，对签到/保活类任务足够。
const wallclockCheckStep = time.Minute

// slotWake waitSlot 的三态结果。
type slotWake int

const (
	slotFired  slotWake = iota // 墙钟已到达计划时点：补跑本批
	slotRearm                  // 排程已变（Reconfigure）：上层重算下一次唤醒
	slotCancel                 // ctx 取消：上层优雅退出
)

// waitSlot 分段等待到 next 的**墙钟**时刻（next 由 nextFire 用 time.Date 构造、
// 不携带单调读数，time.Until 对它是纯墙钟差）。
//
// 为什么不一把 time.NewTimer(time.Until(next)) 睡到底：timer 的等待基于单调时钟，
// macOS / Windows Modern Standby 睡眠会冻结它——睡眠时长不足整个等待时，fire
// 被顺延「睡眠时长」（墙钟已过点、timer 还要继续等），时点被错过且不会立即补跑；
// 睡眠时长超过整个等待时倒是无害的（唤醒瞬间 timer 到期，awaitWakeupGrace 补跑）。
// 分段睡、每段醒来用墙钟重判，把冻结的影响限制在一段之内：睡眠结束后的第一段
// 末尾必然发现「墙钟已越过时点」并立即补跑，偏差上限 = step + 睡眠落段余量。
//
// ctx 取消 / rearmSchedule（在线改配置重排）在每段的 select 里随时返回，段长
// 不影响两者响应性。返回三态见 slotWake。
func (s *Scheduler) waitSlot(ctx context.Context, next time.Time, step time.Duration) slotWake {
	for {
		wallRemain := time.Until(next)
		if wallRemain <= 0 {
			return slotFired
		}
		d := wallRemain
		if d > step {
			d = step
		}
		timer := time.NewTimer(d)
		select {
		case <-ctx.Done():
			timer.Stop()
			return slotCancel
		case <-s.rearmSchedule:
			timer.Stop()
			return slotRearm
		case <-timer.C:
			// 段末回到循环顶用墙钟重判：正常推进时若干段后到点；单调时钟被
			// 睡眠冻结时，墙钟大幅前进，至多一段之后即到点补跑。
		}
	}
}

// schedNow 供测试替换（默认 time.Now）：Run 用它计算下一次唤醒时刻。
var schedNow = time.Now

// Run 主循环，阻塞直到 ctx 取消。
// Reconfigure 触发 rearmSchedule 时提前唤醒重算（新时点/开关立即生效）。
func (s *Scheduler) Run(ctx context.Context) {
	for {
		next, kinds := s.nextWake(schedNow())
		if next.IsZero() {
			// 四类任务全部禁用：不空转，等重排通知（在线改配置重新启用）或退出信号。
			select {
			case <-ctx.Done():
				return
			case <-s.rearmSchedule:
				continue
			}
		}
		switch s.waitSlot(ctx, next, wallclockCheckStep) {
		case slotCancel:
			return
		case slotRearm:
			continue // 排程已变：重算下一次唤醒
		case slotFired:
			// 到点任务在排程时确定（不依赖唤醒时刻的小时数），迟到唤醒也不会漏跑。
			// 迟到唤醒（睡眠跨过槽位时刻，timer 在唤醒瞬间才到期）先等网络宽限：
			// 唤醒瞬间 DNS 未就绪，零宽限派发等于把唯一一次补跑机会打在注定失败
			// 的窗口里（issue #152）；准点触发零延迟不受影响。
			if !awaitWakeupGrace(ctx, next) {
				return // ctx 取消：放弃本批，优雅退出
			}
			// 唤醒时全部并行派发：每类一个 goroutine，慢任务族（如活跃上报
			// 多号 × 间隔 ≈ 数分钟睡眠）不再阻塞同槽其他任务族；返回前等全部
			// 任务收尾（下一轮 nextWake 照旧从"现在"起算，多轮重叠的风险与
			// 串行版相同——nextWake 只挑现在之后的时点）。
			s.runBatch(ctx, kinds)
		}
	}
}

// runBatch 并行派发一批任务（同一唤醒时刻的多类任务），等全部完成返回。
// ctx 取消时由各任务内部的可取消等待快速收尾。
func (s *Scheduler) runBatch(ctx context.Context, kinds []taskKind) {
	var wg sync.WaitGroup
	for i, k := range kinds {
		// 同槽多类任务错峰：整点同时触发签到与旅行（9 点/21 点）、或保活与黑猫时，
		// 两类首波并发砸同一个出口，上游按 IP 限流会先拒掉一部分。按序错开首波即可。
		if i > 0 && !sleepCtx(ctx, time.Duration(i)*batchKindStagger) {
			return // ctx 取消：放弃本批剩余任务
		}
		wg.Add(1)
		go func(k taskKind) {
			defer wg.Done()
			switch k {
			case taskCheckin:
				s.RunCheckinNow()
			case taskTravel:
				s.RunTravelNow()
			case taskActivity:
				s.runActivity(ctx)
			case taskKeepalive:
				s.RunKeepaliveNow()
			case taskBlackcat:
				s.RunBlackcatNow()
			case taskGrowth:
				// 成长任务队列：回调在 panel 侧异步启动（返回不等执行完），nil 未挂载则跳过。
				s.schedMu.Lock()
				hook := s.cfg.GrowthHook
				s.schedMu.Unlock()
				if hook != nil {
					hook()
				}
			case taskReport:
				// 积分到期日报：只读池内快照，不发上游请求。
				s.SendExpiryDigest()
			}
		}(k)
	}
	wg.Wait()
}

// sleepCtx 可取消的等待：ctx 取消立即返回 false（优雅停机不必等限速睡醒），
// 等满返回 true。d<=0 立即放行。
func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// RunCheckinNow 立即对所有账号执行签到 + 余额刷新 + 解冻。
// 冷却中的账号也参与（签到就是为了解冻它们）；禁用账号默认跳过——
// 若 schedule.include_disabled_in_tasks 打开则一并执行（禁用只关选号，不停保号）。
// 旅行已从签到剥离为独立排程（travel_hours），不再搭签到便车。
// 末尾追加连登管家（streak.go）：可兑换档位自动兑换 + 抽奖次数自动抽完——
// 连登兑换按天数解锁，挂在每日签到后即「到天数那天自动完成兑换→抽奖闭环」。
func (s *Scheduler) RunCheckinNow() {
	expiringSoon := s.ExpiringSoonWindow()
	includeDisabled := s.includeDisabledInTasks()
	// 本轮统计（告警用）：只有出现失败才推送，全成功不打扰。
	var okN, alreadyN, failN, balanceFailN, skipN int
	// 失败分两类记：签到本身失败（上游拒绝/网络）和余额查询失败，汇总行和告警都要能区分——
	// 以前合成一份只进告警，日志里只剩「失败 1」一个数，看不出是签到被拒还是查不到余额。
	var checkinFails, balanceFails []string
	// skipDetail 被本轮跳过（一个上游请求都没发）的号与原因：以前这四处 continue 全静默，
	// 面板上「这个号今天怎么没有签到流水」只能靠翻代码猜（issue #403 同源的排查成本）。
	var skipDetail []string
	skip := func(st pool.Status, why string) {
		skipN++
		skipDetail = append(skipDetail, logfmt.Label(st.UID, st.Nickname)+"："+why)
	}
	for i, st := range s.cfg.Pool.List() {
		s.gapWait(i)
		if st.Disabled && !includeDisabled {
			skip(st, "已禁用（schedule.include_disabled_in_tasks 未开）")
			continue
		}
		if st.ProxyBlocked != "" {
			skip(st, "代理池拦住："+st.ProxyBlocked)
			continue // 代理池拦着（代理不通、在等代理、没绑代理）：请求出不去
		}
		a := s.cfg.Pool.AuthByUID(st.UID)
		if a == nil || a.RefreshTokenValue() == "" {
			skip(st, "没有 refresh token")
			continue
		}
		// 企业版无签到体系：上游对 POST /v2/billing/meter/daily-checkin 直接
		// 400 code 10001「企业账号不支持该操作」。跳过签到，但**不 continue**——
		// 下方余额查询照常跑（企业额度走 get-enterprise-user-usage 口径，且是
		// credit_floor 判定与面板额度展示的唯一数据源）。
		// 国际版个人号自桌面端 5.12.5 起已开放每日签到（productFeatures.DisableCheckin=false），
		// 与国内版共用 /v2/billing/meter/{checkin-activity-status,daily-checkin}（按域走各自 base）；
		// 后续的连登兑换 runStreakBonus 因国际版 UserGrowth 仍关闭继续跳过 global。
		if !a.IsEnterprise() {
			if err := retrySoftRate(func() error { return s.cfg.Upstream.DailyCheckin(a) }); err != nil {
				// "今天已签到"是幂等成功（上游对重复签到返回 code!=0），不再当失败打 error 行。
				if upstream.IsAlreadyCheckin(err) {
					s.cfg.Pool.ClearSessionDead(st.UID)
					s.cfg.Pool.NoteCheckinDone(st.UID)
					alreadyN++
					log.Printf("checkin %s: 今天已签到（幂等）", logfmt.Label(st.UID, st.Nickname))
				} else {
					failN++
					checkinFails = append(checkinFails, logfmt.Label(st.UID, st.Nickname)+"："+err.Error())
					log.Printf("checkin %s: %v", logfmt.Label(st.UID, st.Nickname), err)
					if upstream.IsSessionDead(err) {
						if !st.Disabled && s.cfg.Pool.NoteSessionDeadAuth(a) {
							log.Printf("checkin %s: 连续 %d 次 12153 session dead — 禁用", logfmt.Label(st.UID, st.Nickname), pool.SessionDeadThreshold())
							s.probeSessionStatus(context.Background(), a, false)
						}
						// 会话已明确 12153 吊销：同轮不再继续查余额/跑连登，避免重复撞 401。
						continue
					}
				}
				// 其余业务错误也继续走余额查询
			} else {
				// 首次签到成功此前静默——排查「签到到底跑没跑」时无迹可循（幂等行只在
				// 重复触发时出现），成功也落一行。
				s.cfg.Pool.ClearSessionDead(st.UID)
				s.cfg.Pool.NoteCheckinDone(st.UID)
				okN++
				log.Printf("checkin %s: 签到成功", logfmt.Label(st.UID, st.Nickname))
			}
		}
		// 分桶查余额：配置窗口内的积分单独标记，同时记录最早未来到期批次与
		// 按自然日聚合的全部批次（首页快照与「检查」共用同一口径）。
		remain, total, expiring, earliestAt, earliestRemaining, buckets, err := fetchUserSnapshot(s, a, expiringSoon)
		if err != nil {
			balanceFailN++
			balanceFails = append(balanceFails, logfmt.Label(st.UID, st.Nickname)+"：余额查询失败（"+err.Error()+"）")
			log.Printf("user-resource %s: %v", logfmt.Label(st.UID, st.Nickname), err)
			if upstream.IsSessionDead(err) && !st.Disabled {
				if s.cfg.Pool.NoteSessionDeadAuth(a) {
					log.Printf("user-resource %s: 连续 %d 次 12153 session dead — 禁用", logfmt.Label(st.UID, st.Nickname), pool.SessionDeadThreshold())
					s.probeSessionStatus(context.Background(), a, false)
				}
			}
			continue
		}
		s.cfg.Pool.ClearSessionDead(st.UID)
		s.cfg.Pool.ReenableIfCredits(st.UID, remain, total)
		s.cfg.Pool.SetCreditsSnapshot(st.UID, pool.CreditsSnapshot{
			Remain:            remain,
			Total:             total,
			Expiring:          expiring,
			EarliestAt:        earliestAt,
			EarliestRemaining: earliestRemaining,
			ExpiryBuckets:     poolExpiryBuckets(buckets),
		})
	}
	// 每轮都留一行汇总（不是只在失败时）：面板「这个号今天怎么没签到流水」看这一行就够——
	// 跳过和失败的号都把原因带上。失败以前只进告警，日志里只剩「失败 1」一个数，看不出
	// 是上游拒了签到、还是只查不到余额（号没到期没限流却报失败，多半要看这一行）。
	summary := "checkin 汇总：成功 " + itoa(okN) + " / 已签到 " + itoa(alreadyN) +
		" / 失败 " + itoa(failN) + " / 跳过 " + itoa(skipN)
	if d := head(checkinFails, 10); len(d) > 0 {
		summary += "；失败明细 " + strings.Join(d, "；")
	}
	if d := head(balanceFails, 10); len(d) > 0 {
		summary += "；余额查询失败 " + strings.Join(d, "；")
	}
	if d := head(skipDetail, 10); len(d) > 0 {
		summary += "；跳过明细 " + strings.Join(d, "；")
	}
	log.Printf("%s", summary)
	s.RunStreakBonusNow()
	// 失败才告警：全成功是常态，每天推两条「一切正常」会让通知变成噪音，
	// 真正出事时反而被忽略。明细带昵称与错误原文，手机上看一条就知道该修哪个号。
	if failN > 0 || balanceFailN > 0 {
		detail := head(append(append([]string{}, checkinFails...), balanceFails...), 6)
		s.notifier.Send(notify.LevelWarn, "签到异常",
			"成功 "+itoa(okN)+" / 已签到 "+itoa(alreadyN)+" / 失败 "+itoa(failN)+
				" / 余额查询失败 "+itoa(balanceFailN)+"\n"+strings.Join(detail, "\n"))
	}
}

// gapWait 批量任务在账号之间等一小段：不是限速而是错峰（见 Config.AccountGap）。
// i==0 不等，第一个号仍按整点出发；抖动按序错开，避免每轮节奏完全一致。
func (s *Scheduler) gapWait(i int) {
	if i == 0 || s.cfg.AccountGap <= 0 {
		return
	}
	time.Sleep(s.cfg.AccountGap + time.Duration(i%3)*s.cfg.AccountGap/5)
}

// 批量任务的上游保护参数（对齐上游 a3bf839 的实测口径）。
const (
	// taskRetryDelay 签到/余额查询遇 429 软限流时的退避间隔：整点批量打同一出口，
	// 上游按 IP 限流会把连发的前几个号拒掉，退避一次通常就能过去。
	taskRetryDelay = 3 * time.Second
	// balanceRefreshConcurrency 余额刷新最大并发。全池同时建连（几十个号）会把容器
	// DNS 打爆、也容易撞上游维护接口限流，实测 3 并发足够快且稳。
	balanceRefreshConcurrency = 3
)

// batchKindStagger 同一时刻多类任务（如 9 点签到 + 旅行）的首波错开间隔。
// 变量而非常量：排程测试把整批同时触发，置 0 才不会拖慢用例。
var batchKindStagger = 3 * time.Second

// isSoftRateError 是否上游 429 软限流（不含「今天已签到」这类幂等拒绝：
// 它同样是 code!=0，但重试没有意义）。
func isSoftRateError(err error) bool {
	if err == nil || upstream.IsAlreadyCheckin(err) {
		return false
	}
	var ue *upstream.Error
	return errors.As(err, &ue) && ue.Kind == upstream.ErrSoftRate
}

// retrySoftRate 对 429 软限流退避重试一次；其它错误原样返回。只补 429——
// 5xx 与网络错已由 upstream 内部重试处理，这里再叠一层会放大流量。
func retrySoftRate(fn func() error) error {
	err := fn()
	if !isSoftRateError(err) {
		return err
	}
	time.Sleep(taskRetryDelay)
	return fn()
}

// fetchUserSnapshot 查余额快照（含到期批次），遇 429 退避重试一次。签到后的余额
// 查询与后台余额刷新共用：两者都是整点连发，是最容易被上游限流打中的调用。
func fetchUserSnapshot(s *Scheduler, a *auth.Auth, soon time.Duration) (remain, total, expiring int64, earliestAt time.Time, earliestRemaining int64, buckets []upstream.ExpiryBucket, err error) {
	err = retrySoftRate(func() error {
		var e error
		remain, total, expiring, earliestAt, earliestRemaining, buckets, e = s.cfg.Upstream.UserResourceSnapshot(a, soon)
		return e
	})
	return
}

// head 取前 n 项：日志一行、推送一条，多的靠面板明细看。
func head(list []string, n int) []string {
	if len(list) > n {
		return list[:n]
	}
	return list
}

// itoa 小整数转字符串（告警文案用，避免为此引入 strconv 的重复 import 语义）。
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

// RunActivityNow 立即对池内所有可用账号执行一次对话活跃上报。
// 禁用账号默认跳过（schedule.include_disabled_in_tasks 打开时一并上报）；
// 无 AccessToken 的跳过；账号间限速 activityAccountDelay。
// CN 与 global 账号**都上报**（PR #45 实测国际版 /v2/report 在 workbuddy.ai 上
// code=0 OK，点亮连登）；一条上报同时点亮 growth 连登 + 解锁 first_buddy 任务。
// 上报成功后续跑 streak 自检（checkActivityStreak）：回读连登天数，发现
// 「上报 200 但 streak 没涨」的静默丢弃（只读 oracle，不做重试）。
// RunActivityNow 是无 ctx 的外部入口（面板/测试一次性触发）；排程主循环走
// runActivity（ctx 取消时立即放弃剩余账号，不等限速睡满）。
func (s *Scheduler) RunActivityNow() {
	s.runActivity(context.Background())
}

// runActivity 活跃上报遍历，随 ctx 取消立即退出。
func (s *Scheduler) runActivity(ctx context.Context) {
	first := true
	includeDisabled := s.includeDisabledInTasks()
	for _, st := range s.cfg.Pool.List() {
		if st.Disabled && !includeDisabled {
			continue
		}
		if st.ProxyBlocked != "" {
			continue // 代理池拦着（代理不通、在等代理、没绑代理）：请求出不去
		}
		a := s.cfg.Pool.AuthByUID(st.UID)
		if a == nil || a.AccessTokenValue() == "" {
			continue
		}
		// 企业版跳过活跃上报：/v2/report 本身返回 200（不报错），但它唯一的作用是
		// 点亮 growth 连登天数 / 解锁 first_buddy 领养——这两者对企业号都是 403
		// （「growth system is only available for personal users」），即**零收益**。
		// 该类"静默无效"最易被忽略（日志无异常），故显式跳过，不给上游多发一次请求。
		// 企业切换会话（token_source=enterprise_switch）同跳：report 返回 200 却被
		// 上游静默丢弃（连登不涨），同样是零收益（见 auth.IsEnterpriseSession）。
		if a.IsEnterpriseSession() {
			continue
		}
		// global 账号同样上报（PR #45 实测国际版 /v2/report 在 workbuddy.ai 上 code=0 OK，
		// 点亮连登）；realmBase 路由/头由 upstream.billingJSON/BillingHeaders 按 realm 切，
		// 无需改动 upstream。此处曾按「D4 门控：global 无活跃体系」跳过 global，实测该
		// 判断不成立——国际版 /v2/report 可用，跳过即国际版账号永远点不亮连登（上游
		// a190252 同口径修复）。checkin/travel 的 global 门控不受影响，仍跳过。
		if !first {
			if !sleepCtx(ctx, activityAccountDelay) {
				return // 优雅停机：不等限速睡满，剩余账号下轮再报
			}
		}
		first = false
		if err := s.cfg.Upstream.ReportChatActivity(a, upstream.NewConversationID(), ""); err != nil {
			log.Printf("activity %s: %v", logfmt.Label(a.UID, a.Nickname), err)
			continue
		}
		s.checkActivityStreak(a) // 上报成功 → 回读 streak 自检
	}
}

// checkActivityStreak 上报成功后回读连登天数（只读 oracle，发现静默失败）。
// 背景：REPORT-active-map.md §2 实测「上报 200 但静默丢弃」（缺 userId 时 progress 不动），
// 上报 200 ≠ streak 计分——需要回读验证闭环。
// 异常检测口径：days==0 → warn（report OK but streak.days=0 (silent drop?)）；
// GET 失败 → warn 但不影响主流程（上报本身已成功，按天幂等，不做重试）。
// 日志每号一行、一眼可 grep：`activity %s: streak days=%d`（成功也打，方便对账）。
// 返回 true 表示「上报 OK 但 streak 可疑」（days==0 或回读失败），供测试断言。
func (s *Scheduler) checkActivityStreak(a *auth.Auth) bool {
	days, err := s.cfg.Upstream.GrowthStreak(a)
	if err != nil {
		log.Printf("activity %s: streak check failed (report OK): %v", logfmt.Label(a.UID, a.Nickname), err)
		return true
	}
	if days == 0 {
		log.Printf("activity %s: report OK but streak.days=0 (silent drop?)", logfmt.Label(a.UID, a.Nickname))
		return true
	}
	log.Printf("activity %s: streak days=%d", logfmt.Label(a.UID, a.Nickname), days)
	return false
}

// RunKeepaliveNow 立即对所有账号刷新 token；session 死亡的自动禁用。
// 禁用账号默认跳过；若 schedule.include_disabled_in_tasks 打开，禁用号也会续期 token
// （这是轮换用法下把闲置号保持可用的关键），但**不再对已禁用的号重复计数 12153**——
// 它已经是终态，再计一次只会打出一行「— 禁用」的误导日志。
// 12153 禁用走 Pool.NoteSessionDead 的**连续计数**语义：一次刷新失败不再立即杀号，
// 连续 sessionDeadThreshold 次（3 次）才禁用（P0-1：13 个 disabled 号全是历史误判）。
// 刷新成功 → ClearSessionDead 清计数（错误判定的账号有复活路径）。
func (s *Scheduler) RunKeepaliveNow() {
	includeDisabled := s.includeDisabledInTasks()
	// 每轮汇总：以前只有失败才打一行，成功是静默的——「今天到底刷没刷」只能翻
	// auths 文件的 mtime 猜。汇总行带成功/失败数与失败明细（含 uid 短码）。
	var okN, failN, skipN int
	var fails, skips []string
	for i, st := range s.cfg.Pool.List() {
		s.gapWait(i)
		switch {
		case st.Disabled && !includeDisabled:
			skipN++
			skips = append(skips, logfmt.Label(st.UID, st.Nickname)+"：已禁用")
			continue
		case st.ProxyBlocked != "":
			skipN++
			skips = append(skips, logfmt.Label(st.UID, st.Nickname)+"：代理池拦住")
			continue
		}
		a := s.cfg.Pool.AuthByUID(st.UID)
		if a == nil || a.RefreshTokenValue() == "" {
			skipN++
			skips = append(skips, logfmt.Label(st.UID, st.Nickname)+"：没有 refresh token")
			continue
		}
		if err := s.cfg.Upstream.RefreshToken(a); err != nil {
			failN++
			fails = append(fails, logfmt.Label(st.UID, st.Nickname)+"："+err.Error())
			log.Printf("keepalive %s: %v", logfmt.Label(st.UID, st.Nickname), err)
			var ue *upstream.Error
			if errors.As(err, &ue) && ue.Kind == upstream.ErrSessionDead && !st.Disabled {
				if s.cfg.Pool.NoteSessionDeadAuth(a) {
					log.Printf("keepalive %s: 连续 %d 次 12153 session dead — 禁用", logfmt.Label(st.UID, st.Nickname), pool.SessionDeadThreshold())
					// 账号被终态禁用是不可逆的人工介入点：只有重新扫码能救回来。
					// 这条必须推——不推的话它会静默地从池子里消失，直到某天发现
					// 可用账号少了一个。
					s.notifier.Send(notify.LevelError, "账号已禁用",
						st.Nickname+" 连续 "+itoa(pool.SessionDeadThreshold())+" 次 session dead（12153），已移出账号池，需要重新登录")
					s.probeSessionStatus(context.Background(), a, false)
				}
			}
			continue
		}
		s.cfg.Pool.ClearSessionDead(st.UID) // 刷新成功清误判计数，失败不该累计
		okN++
		if err := a.SaveAtomic(); err != nil {
			log.Printf("keepalive %s save: %v", logfmt.Label(st.UID, st.Nickname), err)
		}
	}
	summary := "keepalive 汇总：成功 " + itoa(okN) + " / 失败 " + itoa(failN) + " / 跳过 " + itoa(skipN)
	if d := head(fails, 10); len(d) > 0 {
		summary += "；失败明细 " + strings.Join(d, "；")
	}
	if d := head(skips, 10); len(d) > 0 {
		summary += "；跳过明细 " + strings.Join(d, "；")
	}
	log.Printf("%s", summary)
}

// poolExpiryBuckets 把 upstream 的按日到期批次转换为 pool 结构。两个包字段同构，
// 手工转换是为了不让底层 pool 反向依赖 upstream。
func poolExpiryBuckets(in []upstream.ExpiryBucket) []pool.ExpiryBucket {
	if len(in) == 0 {
		return nil
	}
	out := make([]pool.ExpiryBucket, len(in))
	for i, b := range in {
		out[i] = pool.ExpiryBucket{Date: b.Date, ExpireAt: b.ExpireAt, Remain: b.Remain}
	}
	return out
}

// RunBalanceRefreshNow 并发查询余额并更新池内 credits。
// 账号范围：默认跳过禁用账号；schedule.include_disabled_in_tasks 打开时一并刷新
// （轮换用法下据此判断下一个该启用谁）。注意 ReenableIfCredits 对 disabled 是
// no-op，所以本开关**不会**导致禁用号被自动解冻——它只让已有账号的积分保持新鲜。
// 解冻语义与签到一致（ReenableIfCredits：余额 > 0 的冷却账号自动解冻），
// 但不做签到；token 平时不主动刷新，仅在上游返回非 12153 的 401 时由 upstream 按需刷新重试一次。
// 供两类入口复用：后台周期任务（StartBalanceRefresh）与面板手动全量刷新。
// RefreshBalanceAsync 后台刷新单个账号的余额（本地积分估算跌破保底时由 Pool 的
// credit-low 回调触发）：与周期余额刷新同一套 fetchUserSnapshot + SetCreditsSnapshot 口径；
// 跳过已禁用或被代理拦截的账号，同账号在途去重避免叠发；遇 12153 与周期余额刷新同口径计次。
func (s *Scheduler) RefreshBalanceAsync(uid string) {
	if uid == "" || s.cfg.Pool == nil || s.cfg.Upstream == nil {
		return
	}
	st, ok := s.cfg.Pool.Status(uid)
	if !ok || st.Disabled || st.ProxyBlocked != "" {
		return
	}
	a := s.cfg.Pool.AuthByUID(uid)
	if a == nil {
		return
	}
	s.lowRefreshMu.Lock()
	if s.lowRefreshInFlight == nil {
		s.lowRefreshInFlight = make(map[string]bool)
	}
	if s.lowRefreshInFlight[uid] {
		s.lowRefreshMu.Unlock()
		return
	}
	s.lowRefreshInFlight[uid] = true
	s.lowRefreshMu.Unlock()
	expiringSoon := s.ExpiringSoonWindow()
	go func() {
		defer func() {
			s.lowRefreshMu.Lock()
			delete(s.lowRefreshInFlight, uid)
			s.lowRefreshMu.Unlock()
		}()
		remain, total, expiring, earliestAt, earliestRemaining, buckets, err := fetchUserSnapshot(s, a, expiringSoon)
		if err != nil {
			log.Printf("balance low-refresh %s: %v", logfmt.Label(uid, a.Nickname), err)
			if upstream.IsSessionDead(err) && !st.Disabled {
				if s.cfg.Pool.NoteSessionDeadAuth(a) {
					log.Printf("balance low-refresh %s: 连续 %d 次 12153 session dead — 禁用", logfmt.Label(uid, a.Nickname), pool.SessionDeadThreshold())
					s.probeSessionStatus(context.Background(), a, false)
				}
			}
			return
		}
		s.cfg.Pool.ClearSessionDead(uid)
		s.cfg.Pool.ReenableIfCredits(uid, remain, total)
		s.cfg.Pool.SetCreditsSnapshot(uid, pool.CreditsSnapshot{
			Remain:            remain,
			Total:             total,
			Expiring:          expiring,
			EarliestAt:        earliestAt,
			EarliestRemaining: earliestRemaining,
			ExpiryBuckets:     poolExpiryBuckets(buckets),
		})
	}()
}

func (s *Scheduler) RunBalanceRefreshNow() {
	// 没装配账号池时无事可做：单测会只构造 Scheduler 验证排程逻辑，
	// 生产路径上池一定非空（main 里先建池再建调度器）。
	if s == nil || s.cfg.Pool == nil {
		return
	}
	// 上游客户端缺席时仍然落完成时刻（面板要显示「数据多久前刷新」）：
	// 只跳过实际请求，不能连时间戳一起丢掉。
	if s.cfg.Upstream == nil {
		s.lastBalanceRefresh.Store(time.Now().UnixNano())
		return
	}
	var wg sync.WaitGroup
	// 限并发：以前每个号一个 goroutine 全量并发，几十个号同时建连会把容器 DNS
	// 打爆、也容易撞上游维护接口限流（上游 a3bf839 实测）。
	sem := make(chan struct{}, balanceRefreshConcurrency)
	expiringSoon := s.ExpiringSoonWindow()
	includeDisabled := s.includeDisabledInTasks()
	for _, st := range s.cfg.Pool.List() {
		if st.Disabled && !includeDisabled {
			continue
		}
		if st.ProxyBlocked != "" {
			continue // 代理池拦着（代理不通、在等代理、没绑代理）：请求出不去
		}
		a := s.cfg.Pool.AuthByUID(st.UID)
		if a == nil {
			continue
		}
		wg.Add(1)
		go func(a *auth.Auth, uid string, disabled bool) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			remain, total, expiring, earliestAt, earliestRemaining, buckets, err := fetchUserSnapshot(s, a, expiringSoon)
			if err != nil {
				log.Printf("balance %s: %v", logfmt.Label(uid, a.Nickname), err)
				// 12153 连续 N 次才禁用（误判防护，同对话侧）：token 刷新已在上游按需重试过，
				// 走到这里仍是 session dead 说明 RT 链真的废了。
				var ue *upstream.Error
				if errors.As(err, &ue) && ue.Kind == upstream.ErrSessionDead && !disabled {
					if s.cfg.Pool.NoteSessionDeadAuth(a) {
						log.Printf("balance %s: 连续 %d 次 12153 session dead — 禁用", logfmt.Label(uid, a.Nickname), pool.SessionDeadThreshold())
						s.probeSessionStatus(context.Background(), a, false)
					}
				}
				return
			}
			s.cfg.Pool.ClearSessionDead(uid)
			s.cfg.Pool.ReenableIfCredits(uid, remain, total)
			s.cfg.Pool.SetCreditsSnapshot(uid, pool.CreditsSnapshot{
				Remain:            remain,
				Total:             total,
				Expiring:          expiring,
				EarliestAt:        earliestAt,
				EarliestRemaining: earliestRemaining,
				ExpiryBuckets:     poolExpiryBuckets(buckets),
			})
		}(a, st.UID, st.Disabled)
	}
	wg.Wait()
	s.lastBalanceRefresh.Store(time.Now().UnixNano())
}

// StartBalanceRefresh 后台周期性余额刷新（独立 ticker goroutine，ctx 取消即停）。
// interval<=0 不启动（schedule.balance_refresh_enabled=false 时 main 不调用即可）。
// 独立于 Run 的小时制排程：余额是分钟级观测量，不值得为它扩展 nextFire 的粒度。
// 运行期可用 SetBalanceInterval 热改间隔（下一轮生效）。
func (s *Scheduler) StartBalanceRefresh(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		return
	}
	s.balanceInterval.Store(int64(interval))
	go func() {
		// 启动即刷一轮：进程重启（含升级到带按日批次的版本）后旧 state 可能没有
		// credits_expiry_buckets；不等第一个 ticker，首页快照就能拿到与「检查」
		// 同口径的完整数据，避免升级后前 5 分钟仍显示旧口径。
		s.RunBalanceRefreshNow()
		var logged time.Duration
		for {
			cur := time.Duration(s.balanceInterval.Load())
			if cur != logged {
				log.Printf("scheduler: 余额后台刷新每 %s（暂停中显示 0s）", cur)
				logged = cur
			}
			if cur <= 0 {
				// 被热改暂停：等重排通知（重新启用时唤醒）或退出。
				select {
				case <-ctx.Done():
					return
				case <-s.rearmBalance:
					continue
				}
			}
			timer := time.NewTimer(cur)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-s.rearmBalance:
				timer.Stop() // 间隔已变：立刻按新值重算
			case <-timer.C:
				s.RunBalanceRefreshNow()
			}
		}
	}()
}

// StartTaskSweep 后台周期性任务补领清扫（独立 ticker goroutine，ctx 取消即停）。
// 与 StartBalanceRefresh 同款结构；interval<=0 不启动（面板关闭开关时 main 不
// 调用即可），运行期可用 SetTaskSweepInterval 热改间隔（下一轮生效）。
//
// 与成长队列（GrowthHook，小时制）的区别：队列执行的是**行为链路**（真实对话、
// 事件上报）成本高；清扫只做 accept/claim 两条幂等读改请求，分钟级跑也几乎零
// 负担，却能补上「达标的任务没人领奖」这条长期缺失的链路（issue #174）。
func (s *Scheduler) StartTaskSweep(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		return
	}
	s.sweepInterval.Store(int64(interval))
	go func() {
		var logged time.Duration
		for {
			cur := time.Duration(s.sweepInterval.Load())
			if cur != logged {
				log.Printf("scheduler: 任务补领清扫每 %s（暂停中显示 0s）", cur)
				logged = cur
			}
			if cur <= 0 {
				// 被热改暂停：等重排通知（重新启用时唤醒）或退出。
				select {
				case <-ctx.Done():
					return
				case <-s.rearmSweep:
					continue
				}
			}
			timer := time.NewTimer(cur)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-s.rearmSweep:
				timer.Stop() // 间隔已变：立刻按新值重算
			case <-timer.C:
				s.schedMu.Lock()
				hook := s.cfg.TaskSweepHook
				s.schedMu.Unlock()
				if hook != nil {
					hook()
				}
			}
		}
	}()
}

// RunTaskSweepNow 立刻跑一轮任务补领清扫（手动触发/测试用）。
func (s *Scheduler) RunTaskSweepNow() {
	s.schedMu.Lock()
	hook := s.cfg.TaskSweepHook
	s.schedMu.Unlock()
	if hook != nil {
		hook()
	}
}

// SetTaskSweepHook 挂载/替换任务补领清扫回调（panel 构造晚于 scheduler，事后接线）。
func (s *Scheduler) SetTaskSweepHook(fn func()) {
	s.schedMu.Lock()
	s.cfg.TaskSweepHook = fn
	s.schedMu.Unlock()
}

func (s *Scheduler) SetTaskSweepInterval(d time.Duration) {
	if d < 0 {
		d = 0
	}
	s.sweepInterval.Store(int64(d))
	poke(s.rearmSweep)
}

// SetBalanceInterval 热改余额刷新间隔；<=0 表示暂停循环（面板关闭该开关时）。
func (s *Scheduler) SetBalanceInterval(d time.Duration) {
	if d < 0 {
		d = 0
	}
	s.balanceInterval.Store(int64(d))
	poke(s.rearmBalance)
}

// BalanceInterval 当前余额后台刷新间隔（0=暂停）。面板 overview 据此告诉用户
// 「到期提醒」卡片的数据节奏，而不是让 5 秒界面轮询冒充数据新鲜度。
func (s *Scheduler) BalanceInterval() time.Duration {
	return time.Duration(s.balanceInterval.Load())
}

// BalanceRefreshedAt 最近一次后台余额刷新的完成时刻（零值 = 尚未跑过）。
func (s *Scheduler) BalanceRefreshedAt() time.Time {
	if v := s.lastBalanceRefresh.Load(); v != 0 {
		return time.Unix(0, v)
	}
	return time.Time{}
}
