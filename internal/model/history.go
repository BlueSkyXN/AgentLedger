package model

// CodexHistoryCorrection 仅在修复预览或执行期间使用。Input 包含缓存读取。
type CodexHistoryCorrection struct {
	SessionID, ParentSessionID, RawSHA256 string
	TimestampMs, ParentTimestampMs        int64
	Before, After                         CodexHistoryUsage
}

type CodexHistoryUsage struct {
	Input, Cached, Output, Reasoning, Total int64
}
