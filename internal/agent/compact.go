package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/leijux/acp-agent/internal/kernel"
)

// 压缩相关的默认值。
const (
	// defaultReserveTokens 为模型响应预留空间（Pi 默认 16384）。
	defaultReserveTokens = 16_384
	// serializeToolResultLimit 序列化 tool result 时的字符上限（Pi 用 2000）。
	serializeToolResultLimit = 2000

	// SoftCompactUsage 是「提示模型主动压缩」的占用比例，对齐上游的
	// minContextLimitPct = 0.45：到这个水位就应告知模型可以压缩了。
	SoftCompactUsage = 0.45
	// maxCompactSpans 是一次 Compact 里最多折几段。
	//
	// 上游 runCompressLoop 一轮能压 10 轮（MAX_LOOP_ROUNDS），但它的折块由
	// 模型调用触发；我们每一段都要一次摘要调用，所以取小值：正常情况合并成
	// 一段就够，只有区间被 gap 切断时才会用到多段。
	maxCompactSpans = 4

	// minOutputTokens 是 max_tokens 的下限。上下文挤到没有输出空间时
	// 也发这个值而不是 0：0 会让 provider 省掉该字段，服务端改用默认上限，
	// 反而更容易超窗。实际下限还会随窗口缩小（见 minOutput）。
	minOutputTokens = 512
	// inputSafetyPct 是输入估算的保守系数（百分比）。估算走字符启发式，
	// 对代码/JSON 仍偏向低估，所以扣输出空间时按偏大值算。
	inputSafetyPct = 115
	// preferredOutputShare 是「值得为输出保留的份额」：窗口 / 8。
	//
	// 它只用于定压缩水位（输出快被挤扁了就压），**不是** max_tokens 的
	// 天花板：上下文还空着时发满模型声明上限完全合法（sum 检验过得去）。
	preferredOutputShare = 8
)

// SummaryPrompt 是生成压缩摘要用的系统提示（对齐 Pi 的 compaction prompt）。
const SummaryPrompt = `你是会话压缩器。把给定的对话历史压缩成一份结构化摘要，供后续继续工作使用。

要求：
1. 保留当前目标、用户明确提出的要求与约束（逐条列出，不要合并）。
2. 保留已做出的决定及其理由（“选了 X 而不是 Y，因为 Z”）。
3. 保留精确的技术产物：文件路径、函数/类型签名、错误原文、版本号、配置项、阈值。
4. 保留结论与关键发现；丢弃冗长的日志、重复的文件读取、已走死的探索（只留一行教训）。
5. 保留未解决的问题与待办。
6. 用简体中文输出，分条列出，不要叙述式长文。

直接输出摘要正文，不要加前缀说明。`

// compactTarget 返回「该压缩了」的输入侧上限：窗口减掉值得为输出保留的份额。
//
// 这个口径对齐上游 billion-context 的 preflight：代理先把 modelContextLimit
// 按本次 max_tokens 下调（reserveOutputHeadroom），再用「payload ≥ 有效窗口」
// 触发折叠。换成输入侧的说法就是：输入一旦吃掉要为输出留的那块，就得折。
//
// 与旧实现（outputAllowance 里还乘 inputSafetyPct = 1.15）的区别：那个系数
// 只该管 max_tokens 的收敛（见 outputBudget），不该灌进压缩水位 —— 估算本身
// 已经偏高，再叠 1.15 就变成「真实占用 50% 就压」，比上游早一整档。
func (a *Agent) compactTarget() int {
	w := a.opts.ContextWindow
	if w <= 0 {
		return 0
	}
	t := w - a.preferredOutputTokens()
	if floor := a.minOutput(); t < floor {
		t = floor
	}
	return t
}

// usedTokens 返回「这次请求实际吃掉的输入」的当前最好读数：
//
//   - provider 报回的计费级 usage（每次响应都刷新，所以在一个 run 里是逐轮新鲜的）；
//   - 没有计费级读数时退回本地估算（偏高，方向偏安全）。
//
// 上游 effectiveTokenCount 是同一套取舍：usage 优先，估算是兜底。
func (a *Agent) usedTokens() int {
	if n := a.usageTokens(); n > 0 {
		return n
	}
	return a.contextTokens()
}

// shouldCompact 判断是否达到「宿主强制压缩」的水位。
//
// 旧实现是 `outputAllowance(used) < preferredOutputTokens()`，等价于
// `used × 1.15 > 窗口 − 预留 − 窗口/8`，落地水位只有 0.65–0.75（1M/384k 是
// 74.7%，128k/8k 是 70.5%），再被估算偏高放大成「真实占用约 50% 就压」。
// 现在 1M/384k 是 87.5%、128k/8k 是 93.7%，与上游「payload 快撑满窗口才折」
// 同档。
//
// 真正的决策（压哪一段、压多少）仍然由 kernel 的 nudge 给出，见 Compact。
func (a *Agent) shouldCompact() bool {
	target := a.compactTarget()
	if target <= 0 {
		return false
	}
	return a.usedTokens() >= target
}

// shouldNudge 判断是否该提醒模型可以主动压缩（SoftCompactUsage）。
func (a *Agent) shouldNudge() bool {
	return a.contextUsage() >= SoftCompactUsage
}

// ---------- preflight（发请求前判「装不装得下」）----------

// inputPressure 是「这次请求会吃多少」的上沿读数：
//
//	max(计费级 usage 基线, 本地 payload 估算)
//
// 与上游 preflightCompressIfNeeded 的 decisionTrigger 同一个式子
// （`Math.max(baselineFloor - imageTokens, textChannel)`）：基线保证已发生的
// 真实占用不被漏掉，估算覆盖「还没有新读数」的第一轮。
func (a *Agent) inputPressure() int {
	used := a.contextTokens()
	if n := a.usageTokens(); n > used {
		used = n
	}
	return used
}

// payloadOverflowsWindow 报告「这次要发的输入」是不是已经装不下。
//
// 闸口是**窗口 − 最小输出**：过了这条线，请求要么被上游 400，要么 max_tokens
// 被挤到 minOutput 以下、回复无缘无故截断。它比 compactTarget（窗口 − 理想
// 输出）更晚，两者分工不同：
//   - compactTarget：日常水位，按 run 内每次响应后的 usage 判定，负责把上下文
//     压回健康区间；
//   - payloadOverflowsWindow：硬闸，只挡「这一次真的装不下」，走的是偏高的
//     估算，所以必须放到最后一线，否则估算偏高会把折叠频率拉起来。
func (a *Agent) payloadOverflowsWindow() bool {
	w := a.opts.ContextWindow
	if w <= 0 {
		return false
	}
	limit := w - a.minOutput()
	if limit <= 0 {
		return false
	}
	return a.inputPressure() >= limit
}

// preflightCompact 在**发请求之前**把装不下的历史折掉。
//
// 位置与口径对齐上游 billion-context 的 `preflightCompressIfNeeded()`：挂在请求
// 发出前，而不是等一轮结束。它补的正是 after-step 检查盖不到的三处：
//   - 恢复一个本来就很长的会话，第一轮请求之前没有任何检查；
//   - 用户粘贴一大段内容（或 steering / follow-up 消息）直接把上下文顶过窗口；
//   - 上一轮被 abort / 是纯对话轮，maybeAutoCompact 没机会跑到。
//
// 失败一律不阻断：压不了就让请求自己试，真超限还有 overflow 重试那条路
// （压一次 + 用更小的 max_tokens 重发），不要把错误变成“发不出请求”。
func (a *Agent) preflightCompact(ctx context.Context) {
	if a.opts.DisableAutoCompact {
		return
	}
	if !a.payloadOverflowsWindow() {
		return
	}
	if _, err := a.Compact(ctx, "", "preflight"); err != nil {
		if errors.Is(err, ErrNothingToCompact) {
			// 没有可压区间：每步都报一次没有意义，交给 overflow 重试兜底。
			return
		}
		a.emit.Emit(ErrorEvent{Err: err})
	}
}

// ---------- 计费级读数（usage）----------

// noteUsage 记录 provider 报回的 usage，供压缩水位与 kernel 使用。
//
// 计入 cacheRead / cacheWrite：缓存命中的前缀同样是这次真正喂进模型的
// prompt，只算 Input 会系统性地把长会话读小。
func (a *Agent) noteUsage(u Usage) {
	n := u.Input + u.CacheRead + u.CacheWrite
	if n <= 0 {
		return
	}
	a.usageMu.Lock()
	a.promptTokens = n
	a.usageMu.Unlock()
}

// usageTokens 返回最近一次响应报回的输入 token 数（0 = 还没有计费级读数）。
func (a *Agent) usageTokens() int {
	a.usageMu.Lock()
	defer a.usageMu.Unlock()
	return a.promptTokens
}

// invalidateUsage 丢弃计费级读数。
//
// 历史被改写（压缩落块、切分支）之后必须丢：旧读数描述的是改写前的 payload，
// 继续拿它当水位会让下一轮误判成「还很高」或「已经很低」。丢掉后退回本地估算，
// 下一次响应就会给出新的真数。
func (a *Agent) invalidateUsage() {
	a.usageMu.Lock()
	a.promptTokens = 0
	a.usageMu.Unlock()
}

// kernelTokens 返回喂给 kernel 的 tokenCount 与它的来源（据实声明）。
//
// 有计费级读数就报 usage：上游的幻压守卫（requireUsageSampleForPressure）
// 与压力档 nudge 靠这个区分「真读数」和「估值」，长期报 estimate 会让压力档
// 被押住、按估值动手。
func (a *Agent) kernelTokens() (int, kernel.TokenCountSource) {
	if n := a.usageTokens(); n > 0 {
		return n, kernel.TokenCountUsage
	}
	return a.contextTokens(), kernel.TokenCountEstimate
}

// contextUsage 返回上下文占用比例（0..1）。
func (a *Agent) contextUsage() float64 {
	if a.opts.ContextWindow <= 0 {
		return 0
	}
	return float64(a.contextTokens()) / float64(a.opts.ContextWindow)
}

// ContextUsage 暴露当前占用比例（供状态栏/测试用）。
func (a *Agent) ContextUsage() float64 { return a.contextUsage() }

// contextTokens 估算当前会发送给模型的 token 数。
func (a *Agent) contextTokens() int {
	return a.estimateInputTokens(
		BuildSystemPrompt(a.opts.Context),
		ProjectMessages(a.opts.Session.Messages()),
		toolSpecs(a.opts.Registry),
	)
}

// estimateInputTokens 估算一次请求的输入侧 token：system prompt + 消息 + 工具定义。
//
// 三者都是实发内容，必须一起算。只算消息会让估算系统性偏低，而低估的
// 唯一后果是「以为还有空间」——然后被上游 400。
func (a *Agent) estimateInputTokens(sys string, msgs []Message, tools []ToolSpec) int {
	return a.opts.TokenCounter(msgs) + EstimateTokens(sys) + EstimateToolSpecsTokens(tools)
}

// ContextTokens 暴露当前上下文估算值（供状态栏/测试用）。
func (a *Agent) ContextTokens() int { return a.contextTokens() }

// minOutput 返回 max_tokens 的下限。
//
// 下限本身也必须随窗口缩放：窗口 1024 时发 512 就可能把输入顶出窗口，
// 而上游要的是 messages + completion ≤ 窗口。
func (a *Agent) minOutput() int {
	if limit := a.opts.ContextWindow / 8; limit < minOutputTokens {
		return limit
	}
	return minOutputTokens
}

// outputReserve 返回给「估算偏差 + 下一轮思考」留的余量，随窗口缩放。
//
// 不能直接用 Options.ReserveTokens：它默认 16384 且与窗口无关，8k/32k 的
// 本地模型会被这个绝对量吃成负数（max_tokens 永远停在下限）。
func (a *Agent) outputReserve() int {
	limit := a.opts.ContextWindow / 8
	if a.opts.ReserveTokens < limit {
		return a.opts.ReserveTokens
	}
	return limit
}

// outputAllowance 返回「给定输入估算下，还能留给输出的 token 数」。
//
// 上游的硬约束是输入 + completion ≤ 窗口，输入按保守系数放大后解出右边：
//
//	max_tokens ≤ 窗口 − used×inputSafetyPct/100 − outputReserve
//
// 它既是 max_tokens 的唯一上界来源（再加上模型自己的声明上限），也是压缩
// 水位的依据 —— 两边用同一个式子，才不会出现「输出已经跌到下限、压缩还没
// 触发」的错位。
func (a *Agent) outputAllowance(used int) int {
	avail := a.opts.ContextWindow - used*inputSafetyPct/100 - a.outputReserve()
	if floor := a.minOutput(); avail < floor {
		return floor
	}
	return avail
}

// preferredOutputTokens 是「值得为输出保留的份额」：min(模型上限, 窗口/8)。
//
// 输出低于它就意味着该压缩了。不拿模型声明的值当水位：deepseek-flash 声明
// 384k 输出（窗口的 37%），拿它当水位等于逼着在 60% 占用就压缩。
func (a *Agent) preferredOutputTokens() int {
	out := a.opts.Model.MaxOutputTokens
	if limit := a.opts.ContextWindow / preferredOutputShare; out <= 0 || out > limit {
		out = limit
	}
	return out
}

// outputBudget 是本次请求实际可用的 max_tokens。
//
// 只受两件事约束：模型声明的上限、以及窗口剩余空间（outputAllowance）。
// 旧实现恒发模型上限，于是 667184(输入) + 384000(输出) > 1048576 直接 400；
// 但反向的错误同样不能犯：拿「理想输出」当天花板会把长生成白白截短。
func (a *Agent) outputBudget(used int) int {
	out := a.opts.Model.MaxOutputTokens
	if out <= 0 {
		out = a.opts.ContextWindow / 4
	}
	if avail := a.outputAllowance(used); avail < out {
		out = avail
	}
	if floor := a.minOutput(); out < floor {
		out = floor
	}
	return out
}

// CompactionResult 是压缩结果。
type CompactionResult struct {
	Summary      string
	TokensBefore int
	TokensAfter  int
	// BlockID 是 kernel 为这次压缩创建的块 id。
	BlockID string
	// StartRef / EndRef 是 kernel 划定的压缩区间引用。
	StartRef string
	EndRef   string
	// Summarized 是被摘要掉的原始消息（调试用）。
	Summarized []Message
}

// ErrNothingToCompact 表示 kernel 判断当前没有可压缩区间。
//
// 它不是错误：上下文里还没有足够大的可压单元（新会话、或全都是一条大消息）。
// 调用方应把它当成「这一轮不需要压」而不是向用户报错 —— 否则水位提前到
// 输出快被挤扁时，每轮都会刷一条 error notice。
var ErrNothingToCompact = errors.New("agent: 没有可压缩区间")

// Compact 执行一次压缩：kernel 划定区间 → 模型生成摘要 → 落成压缩块。
//
// reason 为 "manual" / "threshold" / "overflow"；instructions 是可选的人工侧重
// （对应 /compact <instructions>）。
//
// 返回 err 满足 errors.Is(err, ErrNothingToCompact) 时表示「kernel 没有给出
// 可压区间」（即本次没压，不是失败）。
func (a *Agent) Compact(ctx context.Context, instructions, reason string) (*CompactionResult, error) {
	// 串行化 kernel 复合操作：手动 /compact 可能与正在执行的 context_apply 重叠。
	a.ctxMu.Lock()
	defer a.ctxMu.Unlock()

	ke, err := a.kernelEngine()
	if err != nil {
		return nil, err
	}

	branch := a.opts.Session.ActiveBranch()
	km := kernelMessages(branch)
	if len(km) == 0 {
		return nil, fmt.Errorf("agent: 历史为空，没有可压缩的内容")
	}
	tokensBefore := a.usageTokens()
	if tokensBefore <= 0 {
		tokensBefore = a.contextTokens()
	}

	// 这里的 tokenCount 尽量是计费级读数（provider 报回的 usage），没有才报估算，
	// 与 kernel 的幻压守卫据实对齐。
	kernelTokens := tokensBefore
	source := kernel.TokenCountEstimate
	if a.usageTokens() > 0 {
		source = kernel.TokenCountUsage
	}
	res, err := ke.s.TurnSource(km, kernelTokens, source)
	if err != nil {
		return nil, err
	}
	if err := a.saveKernelState(ke); err != nil {
		return nil, err
	}

	nudge := res.Nudge
	if nudge == nil || len(nudge.CompressibleRanges) == 0 {
		usage := 0.0
		if nudge != nil {
			usage = nudge.ContextUsage
		}
		// 阈值/溢出触发的自动压缩是兜底；拿不出区间时必须报出来：
		// 沉默会把问题推给下一次请求（max_tokens 被挤到下限 → 回复无故截断），
		// 用户看不到「该 /new 或手动 /compact 了」这个信号。
		//
		// 判据是 CompressibleRanges 而不是 nudge.ShouldInject：后者在上游只是
		// 「要不要把提示文本注入对话」的节流开关（frequency / iterationThreshold /
		// growthFloor），拿它做门禁会在区间充足时因为节流窗口没到而整轮跳过。
		return nil, fmt.Errorf(
			"%w（上下文占用 %.0f%%，%d tokens）",
			ErrNothingToCompact, usage*100, tokensBefore,
		)
	}

	// 一次折到水位以下：按需求把**相邻**区间合并成一个更大的 span。
	//
	// 旧实现固定只取 rank-1（最老、刚过 5000 字符的那一小块），一次只能回收
	// 1–2k token，于是「压完还在水位上 → 下一步再压」变成连环小折 —— 与上游
	// preflight「折到装得下为止」的差别就在这里。非相邻区间不能合并（跨过
	// 保护区/活跃块会被 kernel 拒绝），所以规划按段切开。
	need := a.usedTokens() - a.compactTarget()
	if need <= 0 || reason == "manual" {
		// 手动 /compact 与 overflow 重试没有「够不够」的算法，就取最大的一块
		// 有意义收益：rank-1。
		need = nudge.CompressibleRanges[0].Tokens
	}
	plan := planCompaction(nudge.CompressibleRanges, need)
	if len(plan) == 0 {
		return nil, fmt.Errorf("%w（kernel 没有给出可用的合并区间）", ErrNothingToCompact)
	}

	a.emit.Emit(CompactionStartEvent{
		Reason: reason, TokensBefore: tokensBefore, CutEntryID: plan[0].StartRef,
	})

	// 从这行开始的**每一条**失败返回都必须发 CompactionAbortEvent：
	// 订阅方（ACP 的 compaction_update / 界面提示）拿 Start 开头，
	// 只有 End 或 Abort 能收尾，漏一条就是永久 in_progress。
	//
	// 多段压缩的例外见下面 totalCompressed > 0 的分支：已经折掉的段不回滚，
	// 这时必须报 End（历史真的变了），失败原因另发 ErrorEvent —— 把「部分
	// 成功」报成 Abort/failed 会让客户端以为历史没动过。
	abort := func(phase string, err error) error {
		a.emit.Emit(CompactionAbortEvent{Reason: reason, Phase: phase, Err: err})
		return err
	}

	// spanFailure 是一段区间没压成的原因（phase 决定 abort 事件里的阶段）。
	type spanFailure struct {
		phase string
		err   error
	}

	var (
		totalCompressed int
		lastSummary     string
		blockID         string
		folded          []Message
		startRef        = plan[0].StartRef
		endRef          = plan[0].EndRef
		// spanFails 收集「这一段没压成」：某段失败不该抹掉已经压成功的段，
		// 所以记下来继续下一段（各段引用互不相邻，互不影响）。
		spanFails []spanFailure
		// fatal 是「不能再往下走」的错误：kernel 状态已经改了，但落盘或
		// 镜像失败，继续压只会让内存与磁盘 / 投影进一步分叉。
		fatal      error
		fatalPhase string
	)
	fail := func(phase string, r kernel.Range, err error) {
		spanFails = append(spanFails, spanFailure{
			phase: phase,
			err:   fmt.Errorf("%s..%s: %w", r.StartRef, r.EndRef, err),
		})
	}

	for _, r := range plan {
		selected := selectRefRange(res.Messages, r.StartRef, r.EndRef)
		if len(selected) == 0 {
			continue
		}
		summary, err := a.summarizeTranscript(ctx, transcript(selected), instructions)
		if err != nil {
			fail("summarize", r, err)
			continue
		}
		// kernel 对摘要长度有硬下限（50 字符），过短的摘要会被整批拒绝；
		// 这里用区间内消息的概要兵底，避免因为摘要太短而丢掉整次压缩。
		summary = padSummary(summary, selected)

		cr, err := ke.s.ApplyCompression([]kernel.Range{{
			StartRef: r.StartRef,
			EndRef:   r.EndRef,
			Summary:  summary,
		}})
		if err != nil {
			fail("apply", r, err)
			continue
		}
		if err := a.saveKernelState(ke); err != nil {
			fatal, fatalPhase = err, "save"
			break
		}
		if len(cr.Errors) > 0 {
			fail("apply", r, fmt.Errorf("agent: kernel 压缩失败: %s", strings.Join(cr.Errors, "; ")))
			continue
		}
		if cr.Noop || (cr.BlocksCreated == 0 && len(cr.Errors) == 0) {
			// #4521：区间已被块覆盖（例如同一段被并发/重复压缩），历史没变。
			// 后半句是防御：上游若哪天改了 noop 标记的置位点，「0 块 + 0 错误」
			// 也不能当成压缩成功去发 CompactionEndEvent（那会写出一条 Token 不变的假事件）。
			//
			// 记成失败但继续下一段：别的区间可能还压得动，不能因为这一段被
			// 覆盖就整轮放弃。
			spanFails = append(spanFails, spanFailure{
				phase: "noop",
				err: fmt.Errorf("%w（区间 %s..%s 已经被现有压缩块覆盖）",
					ErrNothingToCompact, r.StartRef, r.EndRef),
			})
			continue
		}

		// 把 kernel 的新块镜像成 compaction entry，供 Messages() 投影。
		tokensAfter := tokensBefore - totalCompressed - cr.TokensCompressed
		if tokensAfter < 0 {
			tokensAfter = 0
		}
		mirrored, err := a.mirrorBlocks(ke, cr, tokensBefore, tokensAfter)
		if err != nil {
			// 块已经落了、投影却缺块：继续压只会放大不一致，就此收尾。
			fatal, fatalPhase = err, "mirror"
			break
		}
		if len(mirrored) > 0 && blockID == "" {
			blockID = mirrored[0].BlockID
		}
		totalCompressed += cr.TokensCompressed
		lastSummary = summary
		endRef = r.EndRef
		folded = append(folded, summarizedMessages(a.opts.Session, cr.Blocks)...)

		// 已经回到水位以下就不再多花摘要调用。
		if tokensBefore-totalCompressed <= a.compactTarget() {
			break
		}
	}

	// 一段都没压成：这才是真正的失败，交给 abort 收尾。
	if totalCompressed == 0 {
		if fatal != nil {
			return nil, abort(fatalPhase, fatal)
		}
		if len(spanFails) == 0 {
			return nil, abort("noop", fmt.Errorf("%w（选中的区间都没有可折叠的消息）", ErrNothingToCompact))
		}
		return nil, abort(spanFails[0].phase, firstFailure(spanFails[0].err, len(spanFails)))
	}

	// 压缩成功 → 重置提示节流、丢弃计费级读数（它描述的是压缩前的 payload）。
	a.resetNudge()
	a.invalidateUsage()

	tokensAfter := tokensBefore - totalCompressed
	if tokensAfter < 0 {
		tokensAfter = 0
	}

	result := &CompactionResult{
		Summary:      lastSummary,
		TokensBefore: tokensBefore,
		TokensAfter:  tokensAfter,
		BlockID:      blockID,
		StartRef:     startRef,
		EndRef:       endRef,
		Summarized:   folded,
	}
	a.emit.Emit(CompactionEndEvent{
		Summary: lastSummary, TokensBefore: tokensBefore, TokensAfter: tokensAfter,
		CutEntryID: startRef,
	})
	// 有段没压成：终态仍是 End（历史确实被折叠了），失败原因另报一条
	// ErrorEvent。ACP 的 compaction_update 只有 completed/failed 两态，
	// 把部分成功报成 failed 会让客户端以为上下文没动。
	if len(spanFails) > 0 {
		a.emit.Emit(ErrorEvent{Err: fmt.Errorf("部分区间压缩失败（已折叠的区间不回滚）: %w",
			firstFailure(spanFails[0].err, len(spanFails)))})
	}
	return result, nil
}

// firstFailure 在多个失败里保留第一个：%w 链要留着，调用方靠
// errors.Is(err, ErrNothingToCompact) 区分「没东西可压」和真错。
func firstFailure(err error, n int) error {
	if n <= 1 {
		return err
	}
	return fmt.Errorf("%w（另有 %d 段失败）", err, n-1)
}

// planCompaction 从 kernel 的推荐区间里挑出一批「合并后够用」的连续区间。
//
// 规则：
//   - 只在**引用相邻**（next.startRef == cur.endRef+1）时合并：跨过 gap 的
//     区间会盖住保护区/活跃块，kernel 会整批拒。
//   - 累计 tokens 达到 need 就停手（need <= 0 视为「只要第一段」）。
//   - 最多 maxCompactSpans 段（**包含**正在累积的最后一段），避免一次压缩
//     花掉太多摘要调用。
func planCompaction(ranges []kernel.NudgeRange, need int) []kernel.Range {
	if len(ranges) == 0 {
		return nil
	}
	if need <= 0 {
		need = ranges[0].Tokens
	}
	cur := kernel.Range{StartRef: ranges[0].StartRef, EndRef: ranges[0].EndRef}
	curTokens := ranges[0].Tokens
	var out []kernel.Range
	for _, r := range ranges[1:] {
		if curTokens >= need {
			break
		}
		if refOrdinal(r.StartRef) == refOrdinal(cur.EndRef)+1 {
			cur.EndRef = r.EndRef
			curTokens += r.Tokens
			continue
		}
		// 不相邻：当前段到此为止，另起一段。out 里的段 + cur 才是总数，
		// 所以这里要按 len(out)+1 判上限（旧写法漏算了 cur，能多切一段）。
		if len(out)+1 >= maxCompactSpans {
			break
		}
		out = append(out, cur)
		cur = kernel.Range{StartRef: r.StartRef, EndRef: r.EndRef}
		curTokens = r.Tokens
	}
	return append(out, cur)
}

// minSummaryChars 是 kernel 要求的摘要最小字符数。
const minSummaryChars = 50

// padSummary 在摘要过短时追加区间概要，满足 kernel 的长度下限。
func padSummary(summary string, msgs []kernel.Message) string {
	if len([]rune(summary)) >= minSummaryChars {
		return summary
	}
	var b strings.Builder
	b.WriteString(summary)
	b.WriteString("\n\n被压缩区间包含以下内容：")
	n := 0
	for _, m := range msgs {
		line := firstLine(m.Text, 80)
		if line == "" {
			continue
		}
		b.WriteString("\n- [")
		b.WriteString(string(m.Role))
		b.WriteString("] ")
		b.WriteString(line)
		if n++; n >= 20 {
			break
		}
	}
	return b.String()
}

// saveKernelState 把 kernel 状态快照塞回 Session，随 JSONL 一起落盘。
func (a *Agent) saveKernelState(ke *kernelEngine) error {
	st, err := ke.s.StateJSON()
	if err != nil {
		return fmt.Errorf("agent: 导出 kernel 状态失败: %w", err)
	}
	a.opts.Session.SetKernelState(st)
	return nil
}

// summarizedMessages 把块里的消息 id 还原成 session 中的消息（调试用）。
func summarizedMessages(s *Session, blocks []kernel.Block) []Message {
	var out []Message
	for _, b := range blocks {
		for _, id := range b.DirectMessageIDs {
			e, ok := s.GetEntry(id)
			if !ok || e.Message == nil {
				continue
			}
			out = append(out, e.Message)
		}
	}
	return out
}

// summarizeTranscript 调用模型生成摘要。
func (a *Agent) summarizeTranscript(ctx context.Context, body, instructions string) (string, error) {
	var b strings.Builder
	b.WriteString("以下是需要压缩的会话历史：\n\n")
	b.WriteString(body)
	if strings.TrimSpace(instructions) != "" {
		b.WriteString("\n\n压缩的侧重点：")
		b.WriteString(instructions)
	}

	req := Request{
		SystemPrompt: SummaryPrompt,
		Messages:     []Message{&UserMessage{Content: []Block{TextBlock{Text: b.String()}}, At: now()}},
		Model:        a.opts.SummarizeModel,
		// 压缩请求不携带工具：这是纯文本总结任务。
		Purpose: PurposeSummarize,
	}
	msg, err := a.opts.Summarizer.Stream(ctx, req, nil)
	if err != nil {
		return "", fmt.Errorf("agent: 生成压缩摘要失败: %w", err)
	}
	text := strings.TrimSpace(msg.Text())
	if text == "" {
		return "", fmt.Errorf("agent: 压缩摘要为空")
	}
	return text, nil
}

// serializeConversation 把消息序列化成纯文本，供摘要模型阅读。
func serializeConversation(msgs []Message) string {
	var b strings.Builder
	for _, m := range msgs {
		switch v := m.(type) {
		case *UserMessage:
			b.WriteString("[user] ")
			b.WriteString(blocksText(v.Content))
			b.WriteString("\n")
		case *AssistantMessage:
			b.WriteString("[assistant] ")
			b.WriteString(blocksText(v.Content))
			for _, blk := range v.Content {
				if tc, ok := blk.(ToolCallBlock); ok {
					b.WriteString("\n  [tool-call] ")
					b.WriteString(tc.Name)
					b.WriteString(formatArgs(tc.Arguments))
				}
			}
			if v.ErrorMessage != "" {
				b.WriteString("\n  [error] ")
				b.WriteString(v.ErrorMessage)
			}
			b.WriteString("\n")
		case *ToolResultMessage:
			b.WriteString("[tool-result:")
			b.WriteString(v.ToolName)
			b.WriteString("] ")
			b.WriteString(truncateForSummary(blocksText(v.Content), serializeToolResultLimit))
			b.WriteString("\n")
		case *BashExecutionMessage:
			b.WriteString("[bash] $ ")
			b.WriteString(v.Command)
			b.WriteString("\n")
			b.WriteString(truncateForSummary(v.Output, serializeToolResultLimit))
			b.WriteString("\n")
		case *CustomMessage:
			b.WriteString("[custom:")
			b.WriteString(v.CustomType)
			b.WriteString("] ")
			b.WriteString(blocksText(v.Content))
			b.WriteString("\n")
		case *CompactionSummaryMessage:
			b.WriteString("[previous-summary] ")
			b.WriteString(v.Summary)
			b.WriteString("\n")
		case *BranchSummaryMessage:
			b.WriteString("[branch-summary] ")
			b.WriteString(v.Summary)
			b.WriteString("\n")
		}
	}
	return b.String()
}

// formatArgs 把工具参数渲染成紧凑的一行。
func formatArgs(args map[string]any) string {
	if len(args) == 0 {
		return "()"
	}
	var b strings.Builder
	b.WriteString("(")
	keys := make([]string, 0, len(args))
	for k := range args {
		keys = append(keys, k)
	}
	// 稳定顺序：按 key 排序。
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	for i, k := range keys {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(k)
		b.WriteString("=")
		fmt.Fprintf(&b, "%v", args[k])
	}
	b.WriteString(")")
	return b.String()
}

// truncateForSummary 截断过长文本，首尾保留。
func truncateForSummary(s string, limit int) string {
	if limit <= 0 || len(s) <= limit {
		return s
	}
	head := limit / 2
	tail := limit - head
	return s[:head] + "\n...[截断]...\n" + s[len(s)-tail:]
}
