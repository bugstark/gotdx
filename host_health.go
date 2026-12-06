package gotdx

import (
	"math"
	"sort"
	"time"
)

// HostHealth 是一组可测试的 MAC 主机业务健康参数。
//
// 分数由两类真实样本共同构成：
//   - 每次 MAC 业务请求的实际耗时（quote/minute/kline/盘口等）直接进入当前主机；
//   - 每轮重平衡对全部候选执行一次真实 MACSymbolBars 探活。
//
// 当前主机出现明确慢样本或连续失败时走紧急切换：候选只需一个探活样本且明显更快
// 即可立即迁出，不再等待多轮确认或 10 分钟冷却。正常的小幅差异仍走保守的滞回路径，
// 避免在相邻主机之间来回抖动。
const (
	hostHealthSampleLimit    = 32
	hostHealthMinSamples     = 3
	hostHealthEWMAAlpha      = 0.25
	hostSwitchConfirmCycles  = 3
	hostSwitchHysteresis     = 0.80 // 候选必须比当前快至少 20%，正常切换
	hostSwitchSlowHysteresis = 0.90 // 当前已出现失败/慢样本时，候选快 10% 即可
	hostSwitchCooldown       = 10 * time.Minute
	hostFailurePenalty       = 500 * time.Millisecond
	// 当前 host 连续业务失败达到该次数时走紧急切换：跳过 3 轮确认和冷却，
	// 避免慢 host 继续服务用户。正常慢速优化仍走上面的滞回策略。
	hostSwitchEmergencyFailures = 2
	// 真实行情请求的慢样本阈值。探活只能代表后台 K 线请求，用户点开股票时
	// quote/minute/kline 的尾部延迟必须直接进入健康评分，否则慢主机仍会被
	// lastDataAddr 持续粘住。
	hostRequestSlowLatency = 500 * time.Millisecond
	hostRequestSlowEWMA    = 400 * time.Millisecond
	// 紧急切换要求候选比当前快 30% 以上；避免两台同样慢的主机之间来回抖动。
	hostSwitchLatencyHysteresis = 0.70
	// 紧急路径允许只有一次探活样本的候选参与：当前主机已明确变慢时，
	// 继续等待 3 个样本会额外浪费约两轮探活时间。
	hostSwitchEmergencySamples = 1
	// 持续慢请求时最多每秒触发一次后台重平衡，避免并发长尾把探活打成风暴。
	hostSlowRebalanceMinGap = time.Second
)

// HostSwitchEvent 描述一次已经完成的 MAC 主机切换。
type HostSwitchEvent struct {
	From      string
	To        string
	Reason    string
	FromScore time.Duration
	ToScore   time.Duration
	At        time.Time
}

// hostHealth 是单个地址的 K 线业务延迟统计。
type hostHealth struct {
	samples       []time.Duration
	ewma          time.Duration
	failureStreak int
}

// hostHealthView 是一次排序使用的不可变快照。
type hostHealthView struct {
	Address   string
	Reachable bool
	Samples   int
	EWMA      time.Duration
	P95       time.Duration
	Failures  int
	Score     time.Duration
	Slow      bool
}

// hostSwitchState 保存连续确认与冷却状态。
type hostSwitchState struct {
	candidate    string
	streak       int
	lastSwitchAt time.Time
}

func (h *hostHealth) record(d time.Duration) {
	if h == nil || d <= 0 {
		return
	}
	if len(h.samples) >= hostHealthSampleLimit {
		copy(h.samples, h.samples[1:])
		h.samples[len(h.samples)-1] = d
	} else {
		h.samples = append(h.samples, d)
	}
	if h.ewma <= 0 {
		h.ewma = d
	} else {
		h.ewma = time.Duration(float64(h.ewma)*(1-hostHealthEWMAAlpha) + float64(d)*hostHealthEWMAAlpha)
	}
	h.failureStreak = 0
}

func (h *hostHealth) recordFailure() {
	if h == nil {
		return
	}
	h.failureStreak++
}

func (h *hostHealth) view(address string, reachable bool, fallback time.Duration) hostHealthView {
	v := hostHealthView{
		Address:   address,
		Reachable: reachable,
		Samples:   len(h.samples),
		EWMA:      h.ewma,
		Failures:  h.failureStreak,
	}
	if len(h.samples) > 0 {
		sorted := append([]time.Duration(nil), h.samples...)
		sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
		idx := int(math.Ceil(0.95*float64(len(sorted)))) - 1
		if idx < 0 {
			idx = 0
		}
		if idx >= len(sorted) {
			idx = len(sorted) - 1
		}
		v.P95 = sorted[idx]
	}
	// 样本不足时用本轮探活值兜底，但不允许该候选参与切换。
	if v.Samples < hostHealthMinSamples {
		v.Score = fallback
	} else {
		// EWMA 反映近期趋势，p95 覆盖尾部抖动；两者平均避免单个尖峰主导。
		v.Score = (v.EWMA*3 + v.P95) / 4
		if v.Failures > 0 {
			v.Score += time.Duration(v.Failures) * hostFailurePenalty
		}
	}
	v.Slow = v.EWMA >= hostRequestSlowEWMA
	return v
}

// selectHostTarget 是纯函数，方便单元测试确认：
// 当前 host 可用时，候选必须样本充足、达到滞回阈值并连续确认；
// 当前 host 不可达时直接选择最优可达候选；切换后冷却期内不重复切。
func selectHostTarget(current string, views []hostHealthView, state *hostSwitchState, now time.Time) (string, string) {
	if state == nil {
		return "", "nil-state"
	}

	var currentView *hostHealthView
	for i := range views {
		if views[i].Address == current {
			currentView = &views[i]
			break
		}
	}
	currentUnavailable := current == "" || currentView == nil || !currentView.Reachable
	emergency := currentUnavailable ||
		currentView.Failures >= hostSwitchEmergencyFailures ||
		currentView.Slow
	minSamples := hostHealthMinSamples
	if emergency {
		minSamples = hostSwitchEmergencySamples
	}

	var best *hostHealthView
	for i := range views {
		v := &views[i]
		if !v.Reachable || v.Samples < minSamples || v.Score <= 0 {
			continue
		}
		if best == nil || v.Score < best.Score || (v.Score == best.Score && v.Address < best.Address) {
			best = v
		}
	}
	if best == nil {
		state.candidate = ""
		state.streak = 0
		return "", "no-qualified-candidate"
	}
	if currentUnavailable {
		state.candidate = ""
		state.streak = 0
		return best.Address, "current-unavailable"
	}
	if best.Address == current {
		state.candidate = ""
		state.streak = 0
		return "", "current-fastest"
	}
	// 当前 host 已经连续业务失败：候选可达时立即切换，不等待 3 轮确认/10 分钟冷却。
	if currentView.Failures >= hostSwitchEmergencyFailures {
		state.candidate = ""
		state.streak = 0
		return best.Address, "current-failing"
	}
	// 真实请求延迟已明确退化：候选明显更快时立即迁出，不再等 3 轮确认，
	// 也不受 10 分钟切换冷却限制。相邻主机差距不足 30% 时继续走保守路径。
	if currentView.Slow && float64(best.Score) < float64(currentView.Score)*hostSwitchLatencyHysteresis {
		state.candidate = ""
		state.streak = 0
		return best.Address, "current-slow"
	}
	if !state.lastSwitchAt.IsZero() && now.Sub(state.lastSwitchAt) < hostSwitchCooldown {
		state.candidate = ""
		state.streak = 0
		return "", "cooldown"
	}
	threshold := hostSwitchHysteresis
	if currentView.Failures > 0 {
		threshold = hostSwitchSlowHysteresis
	}
	if float64(best.Score) >= float64(currentView.Score)*threshold {
		state.candidate = ""
		state.streak = 0
		return "", "hysteresis"
	}
	if state.candidate != best.Address {
		state.candidate = best.Address
		state.streak = 1
	} else {
		state.streak++
	}
	if state.streak < hostSwitchConfirmCycles {
		return "", "confirming"
	}
	return best.Address, "confirmed"
}

func (client *Client) recordHostSampleLocked(addr string, elapsed time.Duration) bool {
	if client == nil || addr == "" || elapsed <= 0 {
		return false
	}
	if client.hostHealth == nil {
		client.hostHealth = make(map[string]*hostHealth)
	}
	h := client.hostHealth[addr]
	if h == nil {
		h = &hostHealth{}
		client.hostHealth[addr] = h
	}
	h.record(elapsed)
	slow := elapsed >= hostRequestSlowLatency || h.ewma >= hostRequestSlowEWMA
	if slow {
		if client.slow == nil {
			client.slow = make(map[string]bool)
		}
		client.slow[addr] = true
	} else if client.slow != nil {
		// 只有真正恢复到阈值以内才清慢标记；单次探活成功不能覆盖用户请求的坏样本。
		delete(client.slow, addr)
	}
	return slow
}

func (client *Client) recordHostFailureLocked(addr string) {
	if client == nil || addr == "" {
		return
	}
	if client.hostHealth == nil {
		client.hostHealth = make(map[string]*hostHealth)
	}
	h := client.hostHealth[addr]
	if h == nil {
		h = &hostHealth{}
		client.hostHealth[addr] = h
	}
	h.recordFailure()
	// 让 refillLoop 的 rebalance 周期切到 15s，紧急切换不必等 1 分钟 tick。
	if client.slow == nil {
		client.slow = make(map[string]bool)
	}
	client.slow[addr] = true
}

// recordHostRequest 把一次真实 MAC 行情请求耗时写入主机健康统计。
// 返回值表示当前主机是否已进入慢状态，由调用方在锁外决定是否触发重平衡。
func (client *Client) recordHostRequest(addr string, elapsed time.Duration, err error) bool {
	if client == nil || addr == "" || !client.isMACMode() {
		return false
	}
	client.mu.Lock()
	defer client.mu.Unlock()
	if err != nil {
		client.recordHostFailureLocked(addr)
		return true
	}
	return client.recordHostSampleLocked(addr, elapsed)
}

func (client *Client) noteHostRequest(addr string, elapsed time.Duration, err error) {
	if client == nil {
		return
	}
	if !client.recordHostRequest(addr, elapsed, err) {
		return
	}
	client.mu.Lock()
	now := time.Now()
	if !client.lastSlowRebalanceAt.IsZero() && now.Sub(client.lastSlowRebalanceAt) < hostSlowRebalanceMinGap {
		client.mu.Unlock()
		return
	}
	client.lastSlowRebalanceAt = now
	client.mu.Unlock()
	// 不阻塞当前请求：慢主机已经造成一次长尾，重平衡只影响后续请求。
	go client.rebalancePool(false)
}

// FailoverActiveHost 供上层在请求级超时（底层 socket 尚未返回）时立即上报主机失败。
//
// 这种情况下 executeOnce 还卡在 exchange 内，真实请求样本尚未回到健康统计；
// 若只等 socket 兜底超时，上层重试会继续落回同一台慢主机。该方法同步执行一次
// 全量探活，重试前完成选路；并发调用由 rebalanceMu 合并，只有第一轮会真正探测。
func (client *Client) FailoverActiveHost() {
	if client == nil || !client.isMACMode() {
		return
	}
	client.mu.Lock()
	addr := ""
	if len(client.pool) > 0 {
		addr = client.pool[0].addr
	} else if client.lastAddr != "" {
		addr = client.lastAddr
	}
	if addr != "" {
		client.recordHostFailureLocked(addr)
	}
	client.mu.Unlock()
	client.rebalancePool(true)
}

// hostHealthViewLocked 生成单个地址的健康视图；fallback 是本次 K 线探活的实测值。
func (client *Client) hostHealthViewLocked(addr string, reachable bool, fallback time.Duration) hostHealthView {
	var h *hostHealth
	if client != nil && client.hostHealth != nil {
		h = client.hostHealth[addr]
	}
	if h == nil {
		return hostHealthView{Address: addr, Reachable: reachable, Score: fallback}
	}
	return h.view(addr, reachable, fallback)
}

// HostHealthSnapshot 返回当前 MAC 主机健康快照，供诊断/测试使用。
func (client *Client) HostHealthSnapshot() []hostHealthView {
	if client == nil {
		return nil
	}
	client.mu.Lock()
	defer client.mu.Unlock()
	result := make([]hostHealthView, 0, len(client.hostHealth))
	for addr, h := range client.hostHealth {
		view := h.view(addr, true, 0)
		view.Slow = view.Slow || client.slow[addr]
		result = append(result, view)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Address < result[j].Address })
	return result
}
