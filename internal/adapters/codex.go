package adapters

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/BlueSkyXN/AgentLedger/internal/fingerprint"
	"github.com/BlueSkyXN/AgentLedger/internal/model"
)

const (
	// CodexDuplicatePolicyLedger 是默认、最准确的口径：对累计值 total_token_usage 做
	// per-session 望远镜 delta，跳过冗余重发（delta=0）并整段计入 counter reset。
	CodexDuplicatePolicyLedger = "ledger"
	// CodexDuplicatePolicyCCUsageCompatible 复刻 ccusage 的单次 usage 口径：累计推进时
	// 优先 last_token_usage，last 缺失时使用累计差值，累计未推进时忽略该行。
	CodexDuplicatePolicyCCUsageCompatible = "ccusage_compatible"
)

type CodexAdapter struct {
	usageReview
	duplicatePolicy string
	replayPlan      *codexReplayPlan
	replayStats     codexReplayStats
}

type CodexOptions struct {
	DuplicatePolicy string
}

type codexUsageSnapshot struct {
	Input          int64
	CachedInput    int64
	Output         int64
	Reasoning      int64
	Total          int64
	HasInput       bool
	HasCachedInput bool
	HasOutput      bool
	HasReasoning   bool
	HasTotal       bool
}

type codexModelState struct {
	model      string
	resolution string
	line       int
}

type codexBufferedModelDeclaration struct {
	sessionID  string
	timestamp  int64
	modelState codexModelState
}

type codexTierState struct {
	tier      string
	line      int
	timestamp int64
}

func NewCodexAdapter() *CodexAdapter {
	return NewCodexAdapterWithOptions(CodexOptions{})
}

func NewCodexAdapterWithOptions(options CodexOptions) *CodexAdapter {
	return &CodexAdapter{duplicatePolicy: normalizeCodexDuplicatePolicy(options.DuplicatePolicy)}
}

func (a *CodexAdapter) Name() string { return "codex" }

func normalizeCodexDuplicatePolicy(policy string) string {
	switch strings.TrimSpace(policy) {
	case "", CodexDuplicatePolicyLedger:
		return CodexDuplicatePolicyLedger
	case CodexDuplicatePolicyCCUsageCompatible:
		return CodexDuplicatePolicyCCUsageCompatible
	default:
		return CodexDuplicatePolicyLedger
	}
}

func (a *CodexAdapter) Discover(paths []string) ([]string, error) {
	if len(paths) == 0 {
		paths = []string{"~/.codex/sessions", "~/.codex/archived_sessions"}
	}
	files, err := DiscoverFiles(normalizeCodexDiscoverPaths(paths), []string{".jsonl", ".zst"})
	if err != nil {
		return nil, err
	}
	files = filterCodexRolloutFiles(files)
	sort.SliceStable(files, func(i, j int) bool { return codexSessionPathRank(files[i]) < codexSessionPathRank(files[j]) })
	seen := make(map[string]bool)
	result := make([]string, 0, len(files))
	for _, file := range files {
		key := file
		for dir := filepath.Dir(file); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
			if base := filepath.Base(dir); base == "sessions" || base == "archived_sessions" {
				relative, _ := filepath.Rel(dir, file)
				// 压缩转写期间同基名的 .jsonl 与 .jsonl.zst 可能共存，去重 key
				// 归一到未压缩文件名，避免同一 session 被解析两次。
				if strings.HasSuffix(strings.ToLower(filepath.Base(relative)), ".jsonl.zst") {
					relative = relative[:len(relative)-len(".zst")]
				}
				key = filepath.Join(filepath.Dir(dir), relative)
				break
			}
		}
		if !seen[key] {
			seen[key] = true
			result = append(result, file)
		}
	}
	return result, nil
}

func normalizeCodexDiscoverPaths(paths []string) []string {
	var normalized []string
	seen := map[string]bool{}
	add := func(path string) {
		if !seen[path] {
			seen[path] = true
			normalized = append(normalized, path)
		}
	}
	for _, raw := range paths {
		path := expandHome(raw)
		switch filepath.Base(filepath.Clean(path)) {
		case "sessions":
			add(path)
			archive := filepath.Join(filepath.Dir(path), "archived_sessions")
			if info, err := os.Stat(archive); err == nil && info.IsDir() {
				add(archive)
			}
		case "archived_sessions":
			add(path)
		default:
			found := false
			for _, name := range []string{"sessions", "archived_sessions"} {
				child := filepath.Join(path, name)
				if info, err := os.Stat(child); err == nil && info.IsDir() {
					add(child)
					found = true
				}
			}
			if !found {
				add(path)
			}
		}
	}
	return normalized
}

func (a *CodexAdapter) ParseFile(path string) ([]*fingerprint.ParsedRecord, error) {
	records, _, err := a.ParseFileWithWarnings(path)
	return records, err
}

func (a *CodexAdapter) ParseFileWithWarnings(path string) ([]*fingerprint.ParsedRecord, []string, error) {
	replayMatcher, err := a.replayMatcherFor(path)
	if err != nil {
		return nil, nil, err
	}

	f, err := openCodexRolloutFile(path)
	if err != nil {
		if replayMatcher != nil {
			a.replayStats.fileChanged++
			return nil, nil, &codexReplayQuarantineError{reason: "child file became unavailable after replay preparation"}
		}
		return nil, nil, nil
	}
	defer f.Close()

	var records []*fingerprint.ParsedRecord
	scanner := newJSONLLineReader(f)
	lineNum := 0
	defaultSessionID := extractCodexSession(path)
	sessionPathID := extractCodexSessionPathID(path)
	modelStates := map[string]codexModelState{}
	previousTotals := map[string]codexUsageSnapshot{}
	windows := map[string]*codexCounterWindow{}
	turn := ""

	lastUsageRecords := map[string]*fingerprint.ParsedRecord{}
	tierStates := make(map[string]codexTierState)
	bufferedTiers := make(map[string]codexTierState)
	serviceTier := ""
	compactions := newCodexCompactions()
	replayUsageState := codexReplayUsageState{}
	var bufferedModels []codexBufferedModelDeclaration

	for scanner.Scan() {
		lineNum++
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}

		var obj map[string]interface{}
		if err := json.Unmarshal(line, &obj); err != nil {
			continue
		}

		entryType := getString(obj, "type")
		contextSessionID := extractCodexExplicitSessionID(obj)
		excluded := replayMatcher != nil && replayMatcher.ownership.excludes(lineNum)
		if replayMatcher != nil && replayMatcher.ownership.own == lineNum {
			if !replayMatcher.replaySkipped && replayMatcher.ownership.foreign == 0 && !replayMatcher.ownership.missing {
				applyCodexBufferedModels(modelStates, bufferedModels, replayMatcher)
				for key, v := range bufferedTiers {
					tierStates[key] = v
				}
			}
			replayMatcher.phase = codexReplayDone
			bufferedModels = nil
			clear(bufferedTiers)
		}
		if excluded && (entryType != "event_msg" || getNestedString(obj, "payload", "type") != "token_count") {
			continue
		}
		if entryType == "event_msg" && getNestedString(obj, "payload", "type") == "task_started" {
			turn = getNestedString(obj, "payload", "turn_id")
			clear(compactions.latest)
		}
		if entryType == "compacted" {
			clear(windows)
		}
		if isCodexTaskComplete(obj) {
			turn = ""
			clear(compactions.latest)
		}
		if getNestedString(obj, "payload", "type") == "thread_settings_applied" {
			settings := getMap(getMap(obj, "payload"), "thread_settings")
			if value, exists := settings["service_tier"]; exists {
				text, _ := value.(string)
				state := codexTierState{tier: model.NormalizeServiceTier(text), line: lineNum, timestamp: extractCodexTimestamp(obj)}
				if replayMatcher.pending() {
					bufferedTiers[contextSessionID] = state
				} else {
					tierStates[contextSessionID] = state
				}
			}
		}
		serviceTier = codexTierFor(tierStates, contextSessionID)
		if entryType == "token_usage_record" || entryType == "compacted" {
			state := modelStates[""]
			if scoped, ok := modelStates[contextSessionID]; ok && scoped.line > state.line {
				state = scoped
			}
			compactions.observe(obj, path, lineNum, defaultSessionID, sessionPathID, state, serviceTier, a.duplicatePolicy)
			continue
		}
		if modelName := extractCodexThreadSettingsModel(obj); modelName != "" {
			state := codexModelState{
				model:      modelName,
				resolution: model.ModelResolutionThreadSettings,
				line:       lineNum,
			}
			if replayMatcher.pending() {
				bufferedModels = append(bufferedModels, codexBufferedModelDeclaration{
					sessionID:  contextSessionID,
					timestamp:  extractCodexTimestamp(obj),
					modelState: state,
				})
			} else {
				modelStates[contextSessionID] = state
			}
			continue
		}
		if entryType == "turn_context" {
			if modelName := extractCodexTurnContextModel(obj); modelName != "" {
				state := codexModelState{
					model:      modelName,
					resolution: model.ModelResolutionTurnContext,
					line:       lineNum,
				}
				if replayMatcher.pending() {
					bufferedModels = append(bufferedModels, codexBufferedModelDeclaration{
						sessionID:  contextSessionID,
						timestamp:  extractCodexTimestamp(obj),
						modelState: state,
					})
				} else {
					modelStates[contextSessionID] = state
				}
			}
			continue
		}
		if replayMatcher.pending() && isCodexTaskComplete(obj) {
			continue
		}
		// task_complete may add turn metadata to the preceding usage without
		// changing the stable event identity selected from the usage record.
		if attachCodexTaskTurnIdentity(obj, defaultSessionID, lastUsageRecords) {
			continue
		}

		usage, method, sourceUsage, ok, sourceCumulative := extractCodexUsage(obj, entryType)
		if !ok {
			continue
		}
		replayUsage, replayUsageStatus := extractCodexReplayUsage(obj, &replayUsageState)

		sessionID := extractCodexSessionID(obj, defaultSessionID)
		// codex 每次真实调用后会冗余重发一条相同的 token_count（累计 total 不变），
		// 且 last_token_usage 仅记最后一次调用、会漏掉同一区间内的多次调用。
		// 默认据此基于权威累计值 total_token_usage 做 per-session 望远镜 delta：
		// 累计不变 → delta=0 自动跳过冗余；累计回落（compact 重置）→ 整段计入避免丢量。
		// ccusage_compatible 保留 ccusage 口径：累计推进时优先 last_token_usage，
		// last 缺失时使用逐字段饱和累计差值，累计未推进时忽略该行。
		single := usage
		var prior codexUsageSnapshot
		if sourceCumulative {
			if replayMatcher != nil && replayMatcher.baseline.HasTotal && (sessionID == defaultSessionID || sessionID == replayMatcher.sessionID) {
				previousTotals[sessionID] = replayMatcher.baseline
				replayMatcher.baseline = codexUsageSnapshot{}
			}
			prior = previousTotals[sessionID]
			if a.duplicatePolicy == CodexDuplicatePolicyCCUsageCompatible {
				previous, hasPrevious := previousTotals[sessionID]
				advanced := !hasPrevious || !codexUsageSnapshotEqual(previous, sourceUsage)
				switch {
				case !advanced:
					usage = codexUsageSnapshot{}
					method = model.AccCodexLastTokenUsage
				case !hasCodexLastTokenUsage(obj):
					usage = sourceUsage.delta(previous)
					method = model.AccCodexTotalDelta
				default:
					method = model.AccCodexLastTokenUsage
				}
				previousTotals[sessionID] = sourceUsage
			} else {
				usage = sourceUsage.telescopingDelta(previousTotals[sessionID])
				method = model.AccCodexTotalDelta
				previousTotals[sessionID] = sourceUsage
			}
		}
		if excluded {
			if !usage.isZero() {
				if replayMatcher.ownership.missing {
					a.replayStats.uncertainPrefix++
				} else {
					a.replayStats.ownershipSkipped++
				}
			}
			continue
		}
		// 父文件缺失且界前没有可用累计值时，首条累计中可能仍含父用量。
		// 只计来源明确给出的本次请求，后续仍用已观测到的累计值计算差值。
		if sourceCumulative && !prior.HasTotal && replayMatcher != nil && replayMatcher.ownership.missing &&
			replayMatcher.ownership.own > 0 && lineNum >= replayMatcher.ownership.own {
			if !hasCodexLastTokenUsage(obj) || !single.complete() || single.Total > sourceUsage.Total {
				a.replayStats.uncertainPrefix++
				continue
			}
			usage = single
			method = model.AccCodexLastTokenUsage
		}
		var response *codexCompaction
		if sourceCumulative {
			response = compactions.observeCumulative(sourceUsage, usage, sessionID)
		}
		usage, accountingPartial := usage.reconcileToSourceTotal()
		rawInputTokens := usage.inputPtr()
		storedUsage := usage.storageUsage()

		if replayMatcher.pending() {
			// A cumulative snapshot that did not advance is not part of the
			// policy-independent replay stream. Keep the matcher pending and do
			// not let the compatibility accounting mode turn it into a record.
			if replayUsageStatus == codexReplayUsageUnchanged {
				continue
			}
			if replayUsageStatus != codexReplayUsageComparable {
				if !storedUsage.isZero() {
					a.replayStats.unresolved++
					return nil, nil, &codexReplayQuarantineError{reason: "non-zero usage cannot be compared with the replay stream"}
				}
				continue
			}
			decision, err := replayMatcher.observe(replayUsage)
			if err != nil {
				// A child is all-or-nothing: if its replay cannot be proven, do not
				// return any records that may already have been accumulated.
				a.replayStats.unresolved++
				return nil, nil, err
			}
			if decision.skip {
				a.recordReplaySkip(decision.method, storedUsage.totalTokens())
				continue
			}
			if decision.transitioned {
				applyCodexBufferedModels(modelStates, bufferedModels, replayMatcher)
				bufferedModels = nil
				for key, state := range bufferedTiers {
					if !replayMatcher.replaySkipped || replayMatcher.replayTimestampValid && state.timestamp > 0 && state.timestamp-replayMatcher.lastReplayTimestamp > codexReplayBurstPauseMs {
						tierStates[key] = state
					}
				}
				bufferedTiers = nil
			}
		}

		if storedUsage.isZero() {
			continue
		}
		observability := "full"
		if accountingPartial {
			observability = "partial"
		}

		serviceTier = codexTierFor(tierStates, sessionID)
		parsedModel := extractCodexModel(obj)
		modelName := parsedModel
		modelIsFallback := false
		modelResolution := model.ModelResolutionDirectEvent
		if modelName == "" {
			state, ok := modelStates[""]
			if sessionState, found := modelStates[sessionID]; found && (!ok || sessionState.line > state.line) {
				state, ok = sessionState, true
			}
			if ok && state.model != "" {
				modelName = state.model
				modelResolution = state.resolution
			}
		}
		if modelName == "" {
			modelName = "unknown"
			modelIsFallback = true
			modelResolution = model.ModelResolutionUnknown
		}
		nativeSessionID := extractCodexExplicitSessionID(obj)
		nativeEventID := extractCodexNativeEventID(obj)
		identitySubkey := firstNonEmpty(getString(obj, "segment_id"), getNestedString(obj, "payload", "segment_id"))
		identityKind := "event"
		if nativeEventID == "" {
			if requestID := firstNonEmpty(getString(obj, "request_id"), getNestedString(obj, "payload", "request_id")); requestID != "" {
				nativeEventID, identityKind = requestID, "request"
			} else if messageID := firstNonEmpty(getString(obj, "id"), getString(obj, "message_id")); messageID != "" {
				nativeEventID, identityKind = messageID, "message"
			} else {
				identityKind = "record"
				identitySubkey = stableRecordIdentitySubkey(lineNum, identitySubkey)
			}
		}

		rawJSON, _ := json.Marshal(obj)
		rawHash := sha256Hex(rawJSON)
		totalTokens := storedUsage.totalTokens()
		rec := &fingerprint.ParsedRecord{
			Agent:                 "codex",
			Provider:              "openai",
			Model:                 modelName,
			NativeSessionID:       nativeSessionID,
			NativeEventID:         nativeEventID,
			IdentityKind:          identityKind,
			IdentityScope:         "session",
			IdentitySubkey:        identitySubkey,
			ParserVersion:         "codex-v2",
			Granularity:           "request",
			ModelResolution:       modelResolution,
			TimestampMs:           extractCodexTimestamp(obj),
			SessionID:             sessionID,
			MessageID:             firstNonEmpty(getString(obj, "id"), getString(obj, "message_id")),
			RequestID:             firstNonEmpty(getString(obj, "request_id"), getNestedString(obj, "payload", "request_id")),
			InputTokens:           storedUsage.Input,
			OutputTokens:          storedUsage.Output,
			CacheReadTokens:       storedUsage.CachedInput,
			ReasoningTokens:       storedUsage.Reasoning,
			TotalTokens:           totalTokens,
			SourceTotalTokens:     sourceUsage.sourceTotalPtr(),
			RawInputTokens:        rawInputTokens,
			ObservabilityLevel:    observability,
			ModelIsFallback:       modelIsFallback,
			TokenAccountingMethod: method,
			AccountingProfile:     model.AccountingProfileWithTier(a.duplicatePolicy, serviceTier),
			UsageSpeed:            serviceTier,
			SourceProduct:         "codex-cli",
			SessionPathID:         sessionPathID,
			FingerprintJSON:       string(rawJSON),
			SourceFile:            path,
			LineNumber:            lineNum,
			RawSHA256:             rawHash,
		}
		if sourceCumulative && a.duplicatePolicy == CodexDuplicatePolicyLedger {
			if windows[sessionID] == nil {
				windows[sessionID] = &codexCounterWindow{}
			}
			if !hasCodexLastTokenUsage(obj) {
				single = codexUsageSnapshot{}
			}
			responseID := ""
			if response != nil {
				responseID = response.record.NativeEventID
			}
			if !windows[sessionID].observe(a, rec, turn, firstNonEmpty(nativeEventID, responseID), sourceUsage, single, prior) {
				continue
			}
		}
		if response != nil && response.usage.complete() && rec.RawInputTokens != nil && *rec.RawInputTokens == response.usage.Input &&
			rec.OutputTokens == response.usage.Output && rec.CacheReadTokens == response.usage.CachedInput &&
			rec.ReasoningTokens == response.usage.Reasoning && rec.TotalTokens == response.usage.Total &&
			(nativeEventID == "" || nativeEventID == response.record.NativeEventID) {
			rec.ResponseID = response.record.NativeEventID
		}
		if rec.ObservabilityLevel == "partial" {
			a.replayStats.accountingPartialEvents++
			a.replayStats.accountingPartialTokens += rec.TotalTokens
		}
		records = append(records, rec)
		lastUsageRecords[sessionID] = rec
		lastUsageRecords[""] = rec
	}

	records = append(records, compactions.records()...)
	return records, oversizedLineWarnings(scanner.SkippedLines()), scanner.Err()
}

func codexTierFor(states map[string]codexTierState, session string) string {
	state := states[""]
	if scoped, ok := states[session]; ok && scoped.line > state.line {
		state = scoped
	}
	return state.tier
}

func applyCodexBufferedModels(modelStates map[string]codexModelState, buffered []codexBufferedModelDeclaration, replayMatcher *codexReplayMatcher) {
	if replayMatcher.replaySkipped && !replayMatcher.replayTimestampValid {
		return
	}
	latest := map[string]codexModelState{}
	for _, declaration := range buffered {
		if replayMatcher.replaySkipped && (declaration.timestamp <= 0 || declaration.timestamp-replayMatcher.lastReplayTimestamp <= codexReplayBurstPauseMs) {
			continue
		}
		if current, ok := latest[declaration.sessionID]; !ok || declaration.modelState.line > current.line {
			latest[declaration.sessionID] = declaration.modelState
		}
	}
	for sessionID, state := range latest {
		modelStates[sessionID] = state
	}
}

func hasCodexLastTokenUsage(obj map[string]interface{}) bool {
	payload := getMap(obj, "payload")
	if payload == nil {
		return false
	}
	info := getMap(payload, "info")
	return info != nil && getMap(info, "last_token_usage") != nil
}

func codexUsageSnapshotEqual(left, right codexUsageSnapshot) bool {
	return left.Input == right.Input &&
		left.CachedInput == right.CachedInput &&
		left.Output == right.Output &&
		left.Reasoning == right.Reasoning &&
		left.Total == right.Total
}

// extractCodexUsage 返回 (usage, method, source, ok, sourceCumulative)。
// sourceCumulative 为 true 表示 source 来自累计字段 total_token_usage，
// 调用方据此做望远镜 delta；为 false 表示只有单次样本（last_token_usage 或 headless usage）。
func extractCodexUsage(obj map[string]interface{}, entryType string) (codexUsageSnapshot, string, codexUsageSnapshot, bool, bool) {
	if entryType == "event_msg" {
		payload := getMap(obj, "payload")
		if payload == nil || getString(payload, "type") != "token_count" {
			return codexUsageSnapshot{}, "", codexUsageSnapshot{}, false, false
		}
		info := getMap(payload, "info")
		if info == nil {
			return codexUsageSnapshot{}, "", codexUsageSnapshot{}, false, false
		}
		// 优先使用累计值 total_token_usage（权威、可做 per-session 望远镜 delta）。
		if totalUsage := getMap(info, "total_token_usage"); totalUsage != nil {
			cumulative := codexUsageFromMap(totalUsage)
			last := cumulative
			if lastUsage := getMap(info, "last_token_usage"); lastUsage != nil {
				last = codexUsageFromMap(lastUsage)
			}
			return last, model.AccCodexLastTokenUsage, cumulative, true, true
		}
		// 仅有单次 last_token_usage（无累计）：作为非累计样本直接使用。
		if lastUsage := getMap(info, "last_token_usage"); lastUsage != nil {
			snapshot := codexUsageFromMap(lastUsage)
			return snapshot, model.AccCodexLastTokenUsage, snapshot, true, false
		}
		return codexUsageSnapshot{}, "", codexUsageSnapshot{}, false, false
	}

	if entryType != "" && !hasHeadlessCodexUsage(obj) {
		return codexUsageSnapshot{}, "", codexUsageSnapshot{}, false, false
	}
	for _, container := range []map[string]interface{}{obj, getMap(obj, "data"), getMap(obj, "result"), getMap(obj, "response")} {
		if container == nil {
			continue
		}
		if usage := getMap(container, "usage"); usage != nil {
			snapshot := codexUsageFromMap(usage)
			return snapshot, model.AccCodexHeadlessUsage, snapshot, true, false
		}
	}
	return codexUsageSnapshot{}, "", codexUsageSnapshot{}, false, false
}

func hasHeadlessCodexUsage(obj map[string]interface{}) bool {
	if getMap(obj, "usage") != nil {
		return true
	}
	for _, key := range []string{"data", "result", "response"} {
		if nested := getMap(obj, key); nested != nil && getMap(nested, "usage") != nil {
			return true
		}
	}
	return false
}

func codexUsageFromMap(usage map[string]interface{}) codexUsageSnapshot {
	input, hasInput := firstInt64Field(usage, "input_tokens", "prompt_tokens", "input")
	cached, hasCached := firstInt64Field(usage, "cached_input_tokens", "cache_read_input_tokens", "cached_tokens")
	output, hasOutput := firstInt64Field(usage, "output_tokens", "completion_tokens", "output")
	reasoning, hasReasoning := firstInt64Field(usage, "reasoning_output_tokens", "reasoning_tokens")
	total, hasTotal := firstInt64Field(usage, "total_tokens")
	return codexUsageSnapshot{
		Input: input, CachedInput: cached, Output: output, Reasoning: reasoning, Total: total,
		HasInput: hasInput, HasCachedInput: hasCached, HasOutput: hasOutput, HasReasoning: hasReasoning, HasTotal: hasTotal,
	}
}

func (u codexUsageSnapshot) delta(previous codexUsageSnapshot) codexUsageSnapshot {
	return codexUsageSnapshot{
		Input:          saturatingSub(u.Input, previous.Input),
		CachedInput:    saturatingSub(u.CachedInput, previous.CachedInput),
		Output:         saturatingSub(u.Output, previous.Output),
		Reasoning:      saturatingSub(u.Reasoning, previous.Reasoning),
		Total:          saturatingSub(u.Total, previous.Total),
		HasInput:       u.HasInput,
		HasCachedInput: u.HasCachedInput,
		HasOutput:      u.HasOutput,
		HasReasoning:   u.HasReasoning,
		HasTotal:       u.HasTotal,
	}
}

// telescopingDelta 用累计值还原单步真实增量。previous 为空（本段首条）时直接取
// current；current.Total < previous.Total 视为累计计数器重置（如 compact 压缩上下文），
// 整段计入以避免丢量；其余情况按分量做饱和差。
func (current codexUsageSnapshot) telescopingDelta(previous codexUsageSnapshot) codexUsageSnapshot {
	if !previous.HasTotal || current.Total >= previous.Total {
		return current.delta(previous)
	}
	return current
}

func (u codexUsageSnapshot) isZero() bool {
	return u.Input == 0 && u.CachedInput == 0 && u.Output == 0 && u.Reasoning == 0 && (!u.HasTotal || u.Total == 0)
}

// reconcileToSourceTotal keeps the authoritative source total while bounding
// component deltas when cumulative counters partially reset. Known component
// deltas remain lower-bound detail; observability is marked partial whenever
// they cannot exactly explain the source total.
func (u codexUsageSnapshot) reconcileToSourceTotal() (codexUsageSnapshot, bool) {
	if !u.HasTotal || u.Total < 0 {
		return u, false
	}
	outputSpan := maxInt64(u.Output, u.Reasoning)
	expected := u.Input + outputSpan
	if expected == u.Total {
		return u, false
	}
	if expected < u.Total {
		return u, true
	}
	if outputSpan >= u.Total {
		u.Input = 0
		u.CachedInput = 0
		u.Output = minInt64(u.Output, u.Total)
		u.Reasoning = minInt64(u.Reasoning, u.Total)
		return u, true
	}
	u.Input = minInt64(u.Input, u.Total-outputSpan)
	u.CachedInput = minInt64(u.CachedInput, u.Input)
	return u, true
}

func (u codexUsageSnapshot) storageUsage() codexUsageSnapshot {
	cached := minInt64(u.CachedInput, u.Input)
	u.Input = saturatingSub(u.Input, cached)
	u.CachedInput = cached
	return u
}

func (u codexUsageSnapshot) totalTokens() int64 {
	if u.HasTotal {
		return u.Total
	}
	return u.Input + u.CachedInput + maxInt64(u.Output, u.Reasoning)
}

func (u codexUsageSnapshot) sourceTotalPtr() *int64 {
	if !u.HasTotal {
		return nil
	}
	return int64Ptr(u.Total)
}

func (u codexUsageSnapshot) inputPtr() *int64 {
	if !u.HasInput {
		return nil
	}
	return int64Ptr(u.Input)
}

func extractCodexModel(obj map[string]interface{}) string {
	for _, value := range []string{
		getString(obj, "model"),
		getString(obj, "model_name"),
		getNestedString(obj, "metadata", "model"),
		getNestedString(obj, "payload", "model"),
		getNestedString(obj, "payload", "model_name"),
		getNestedString(obj, "payload", "metadata", "model"),
		getNestedString(obj, "payload", "info", "model"),
		getNestedString(obj, "payload", "info", "model_name"),
		getNestedString(obj, "payload", "info", "metadata", "model"),
		getNestedString(obj, "data", "model"),
		getNestedString(obj, "data", "model_name"),
		getNestedString(obj, "data", "metadata", "model"),
		getNestedString(obj, "result", "model"),
		getNestedString(obj, "result", "model_name"),
		getNestedString(obj, "result", "metadata", "model"),
		getNestedString(obj, "response", "model"),
		getNestedString(obj, "response", "model_name"),
		getNestedString(obj, "response", "metadata", "model"),
	} {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func extractCodexTurnContextModel(obj map[string]interface{}) string {
	for _, value := range []string{
		getNestedString(obj, "payload", "model"),
		getNestedString(obj, "payload", "info", "model"),
		getNestedString(obj, "payload", "metadata", "model"),
		getNestedString(obj, "turn_context", "model"),
	} {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func extractCodexThreadSettingsModel(obj map[string]interface{}) string {
	if getString(obj, "type") != "event_msg" || getNestedString(obj, "payload", "type") != "thread_settings_applied" {
		return ""
	}
	return strings.TrimSpace(getNestedString(obj, "payload", "thread_settings", "model"))
}

func extractCodexSessionID(obj map[string]interface{}, fallback string) string {
	if sessionID := extractCodexExplicitSessionID(obj); sessionID != "" {
		return sessionID
	}
	if strings.TrimSpace(fallback) != "" {
		return fallback
	}
	return "unknown"
}

func extractCodexExplicitSessionID(obj map[string]interface{}) string {
	for _, value := range []string{
		getString(obj, "session_id"),
		getString(obj, "sessionId"),
		getNestedString(obj, "payload", "session_id"),
	} {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// extractCodexNativeEventID selects only source event identifiers. A source
// file name or line number is deliberately not a candidate because relocation
// must not change v3 identity.
func extractCodexNativeEventID(obj map[string]interface{}) string {
	for _, value := range []string{
		getString(obj, "event_id"),
		getString(obj, "eventId"),
		getNestedString(obj, "payload", "event_id"),
		getNestedString(obj, "payload", "eventId"),
		getString(obj, "id"),
		getNestedString(obj, "payload", "id"),
	} {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}

func extractCodexTimestamp(obj map[string]interface{}) int64 {
	for _, key := range []string{"timestamp", "created_at", "createdAt"} {
		if ts := parseTimestamp(obj[key]); ts > 0 {
			return ts
		}
	}
	for _, key := range []string{"data", "result", "response"} {
		if nested := getMap(obj, key); nested != nil {
			for _, tsKey := range []string{"timestamp", "created_at", "createdAt"} {
				if ts := parseTimestamp(nested[tsKey]); ts > 0 {
					return ts
				}
			}
		}
	}
	return 0
}

func attachCodexTaskTurnIdentity(obj map[string]interface{}, fallbackSessionID string, lastUsageRecords map[string]*fingerprint.ParsedRecord) bool {
	if !isCodexTaskComplete(obj) {
		return false
	}
	payload := getMap(obj, "payload")
	sessionID := extractCodexSessionID(obj, fallbackSessionID)
	rec := lastUsageRecords[sessionID]
	if rec == nil {
		rec = lastUsageRecords[""]
	}
	if rec == nil {
		return true
	}

	// v3 records calendar usage only; task_complete contributes turn identity
	// metadata at most.
	if rec.TurnID == "" {
		rec.TurnID = getString(payload, "turn_id")
	}
	return true
}

func isCodexTaskComplete(obj map[string]interface{}) bool {
	return getString(obj, "type") == "event_msg" && getNestedString(obj, "payload", "type") == "task_complete"
}

func extractCodexSession(path string) string {
	return trimCodexRolloutStem(filepath.Base(path))
}

func extractCodexSessionPathID(path string) string {
	cleaned := filepath.Clean(path)
	parts := strings.Split(cleaned, string(filepath.Separator))
	for i, part := range parts {
		if part != "sessions" && part != "archived_sessions" {
			continue
		}
		if i+1 >= len(parts) {
			break
		}
		rel := filepath.Join(parts[i+1:]...)
		rel = trimCodexRolloutStem(rel)
		if part == "archived_sessions" {
			return filepath.ToSlash(filepath.Join("archived_sessions", rel))
		}
		return filepath.ToSlash(rel)
	}
	return extractCodexSession(path)
}

func saturatingSub(current, previous int64) int64 {
	if current < previous {
		return 0
	}
	return current - previous
}

func minInt64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
