package stdio

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/treeol/wakil/internal/core/event"
	"github.com/treeol/wakil/internal/core/sessionclient"
	"github.com/treeol/wakil/internal/proxy"
)

// The wire objects below are owned by the protocol and use snake_case. Event
// payloads are not among them: they go out exactly as the event log stores
// them (event.MarshalPayload).

type stateDTO struct {
	SessionID   string         `json:"session_id"`
	ChatID      string         `json:"chat_id"`
	Title       string         `json:"title"`
	Workspace   string         `json:"workspace"`
	Backend     string         `json:"backend"`
	Model       string         `json:"model"`
	LastSeq     uint64         `json:"last_seq"`
	Transcript  *[]messageDTO  `json:"transcript,omitempty"`
	Consent     consentDTO     `json:"consent"`
	Workflow    *workflowDTO   `json:"workflow"`
	Queued      []queuedPrompt `json:"queued"`
	StartupNote string         `json:"startup_note"`
	Info        infoDTO        `json:"info"`
}

type messageDTO struct {
	Role       string        `json:"role"`
	Content    *string       `json:"content"`
	ToolCalls  []toolCallDTO `json:"tool_calls,omitempty"`
	ToolCallID string        `json:"tool_call_id,omitempty"`
	Name       string        `json:"name,omitempty"`
	Images     []imageDTO    `json:"images,omitempty"`
}

type toolCallDTO struct {
	ID       string      `json:"id"`
	Type     string      `json:"type"`
	Function functionDTO `json:"function"`
}

type functionDTO struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// imageDTO names an attached image for display. The image data stays in the
// process; a transcript would otherwise carry every image as base64.
type imageDTO struct {
	Path string `json:"path"`
	MIME string `json:"mime"`
	Size int    `json:"size"`
}

type consentDTO struct {
	AutoApprove             bool `json:"auto_approve"`
	AllowDestructive        bool `json:"allow_destructive"`
	AllowReads              bool `json:"allow_reads"`
	PendingAutoGrant        bool `json:"pending_auto_grant"`
	PendingDestructiveGrant bool `json:"pending_destructive_grant"`
}

type workflowDTO struct {
	Task      string `json:"task"`
	Phase     string `json:"phase"`
	StepCount int    `json:"step_count"`
	StepIdx   int    `json:"step_idx"`
	PlanPath  string `json:"plan_path"`
}

// queuedPrompt is one prompt the server holds for after the running turn.
type queuedPrompt struct {
	Text string `json:"text"`
}

type infoDTO struct {
	ChatID          string         `json:"chat_id"`
	BaseURL         string         `json:"base_url"`
	LastBackend     string         `json:"last_backend"`
	Cwd             string         `json:"cwd"`
	ExecMode        string         `json:"exec_mode"`
	LastLatencyMs   int64          `json:"last_latency_ms"`
	SelectedBackend string         `json:"selected_backend"`
	ConfigBackend   string         `json:"config_backend"`
	EffectiveModel  string         `json:"effective_model"`
	SubagentModel   string         `json:"subagent_model"`
	ReaderModel     string         `json:"reader_model"`
	WriterModel     string         `json:"writer_model"`
	ReaderEndpoint  string         `json:"reader_endpoint"`
	WriterEndpoint  string         `json:"writer_endpoint"`
	RunningWriters  []string       `json:"running_writers"`
	PromptNote      string         `json:"prompt_note"`
	Image           string         `json:"image"`
	OracleLabel     string         `json:"oracle_label"`
	OracleOn        bool           `json:"oracle_on"`
	SearXngURL      string         `json:"searxng_url"`
	MentionBase     string         `json:"mention_base"`
	Endpoints       []string       `json:"endpoints"`
	Context         contextDTO     `json:"context"`
	ConvLen         int            `json:"conv_len"`
	TranscriptSize  int            `json:"transcript_size"`
	WorkflowLabel   string         `json:"workflow_label"`
	RawTools        bool           `json:"raw_tools"`
	ContextMode     string         `json:"context_mode"`
	PromptMode      string         `json:"prompt_mode"`
	MCPServers      []mcpServerDTO `json:"mcp_servers"`
	SearxngTools    []string       `json:"searxng_tools"`
	Grounding       []groundingDTO `json:"grounding"`
	Costs           costsDTO       `json:"costs"`
}

type contextDTO struct {
	Limit           int    `json:"limit"`
	Usable          int    `json:"usable"`
	Used            int    `json:"used"`
	Exact           bool   `json:"exact"`
	Source          string `json:"source"`
	ModelUnresolved bool   `json:"model_unresolved"`
}

type mcpServerDTO struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Tools  int    `json:"tools"`
}

type groundingDTO struct {
	Type  string `json:"type"`
	Label string `json:"label"`
}

type costsDTO struct {
	TotalUSD float64      `json:"total_usd"`
	Rows     []costRowDTO `json:"rows"`
}

type costRowDTO struct {
	Source           string  `json:"source"`
	Category         string  `json:"category"`
	Calls            int     `json:"calls"`
	InputTokens      int64   `json:"input_tokens"`
	OutputTokens     int64   `json:"output_tokens"`
	CachedTokens     int64   `json:"cached_tokens"`
	CacheWriteTokens int64   `json:"cache_write_tokens"`
	CostUSD          float64 `json:"cost_usd"`
	EstimatedUSD     float64 `json:"estimated_usd"`
	Priced           bool    `json:"priced"`
}

// infoParams is the payload of the info notification.
type infoParams struct {
	Info     infoDTO        `json:"info"`
	Consent  consentDTO     `json:"consent"`
	Workflow *workflowDTO   `json:"workflow"`
	Queued   []queuedPrompt `json:"queued"`
	Note     string         `json:"note,omitempty"`
}

// eventParams is the envelope of the event notification.
type eventParams struct {
	SessionID string          `json:"session_id"`
	Seq       uint64          `json:"seq"`
	Ts        string          `json:"ts"`
	Kind      string          `json:"kind"`
	Class     string          `json:"class"`
	Payload   json.RawMessage `json:"payload"`
}

type progressParams struct {
	Text string `json:"text"`
}

// list returns s, or an empty slice for nil, so a list encodes as [] and a
// client never has to handle null.
func list[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func buildState(snap sessionclient.ClientSnapshot, info sessionclient.InfoSnapshot, consent sessionclient.Consent, lastSeq event.Seq, startupNote string, withTranscript bool) stateDTO {
	st := stateDTO{
		SessionID:   string(snap.SessionID),
		ChatID:      snap.ChatID,
		Title:       snap.Title,
		Workspace:   snap.Workspace,
		Backend:     snap.Backend,
		Model:       snap.Model,
		LastSeq:     uint64(lastSeq),
		Consent:     buildConsent(consent),
		Workflow:    buildWorkflow(snap.Workflow),
		Queued:      []queuedPrompt{},
		StartupNote: startupNote,
		Info:        buildInfo(info),
	}
	if withTranscript {
		msgs := buildTranscript(snap.Conv)
		st.Transcript = &msgs
	}
	return st
}

func buildTranscript(conv []proxy.Message) []messageDTO {
	out := make([]messageDTO, 0, len(conv))
	for _, m := range conv {
		d := messageDTO{
			Role:       m.Role,
			Content:    m.Content,
			ToolCallID: m.ToolCallID,
			Name:       m.Name,
		}
		for _, tc := range m.ToolCalls {
			d.ToolCalls = append(d.ToolCalls, toolCallDTO{
				ID:       tc.ID,
				Type:     tc.Type,
				Function: functionDTO{Name: tc.Function.Name, Arguments: tc.Function.Arguments},
			})
		}
		for _, img := range m.Images {
			d.Images = append(d.Images, imageDTO{Path: img.Path, MIME: img.MIME, Size: img.Size})
		}
		out = append(out, d)
	}
	return out
}

func buildConsent(c sessionclient.Consent) consentDTO {
	return consentDTO{
		AutoApprove:      c.AutoApprove,
		AllowDestructive: c.AllowDestructive,
		AllowReads:       c.AllowReads,
	}
}

func buildWorkflow(wf *sessionclient.WorkflowSnapshot) *workflowDTO {
	if wf == nil {
		return nil
	}
	return &workflowDTO{
		Task:      wf.Task,
		Phase:     wf.Phase,
		StepCount: wf.StepCount,
		StepIdx:   wf.StepIdx,
		PlanPath:  wf.PlanPath,
	}
}

func buildInfo(in sessionclient.InfoSnapshot) infoDTO {
	out := infoDTO{
		ChatID:          in.ChatID,
		BaseURL:         in.BaseURL,
		LastBackend:     in.LastBackend,
		Cwd:             in.Cwd,
		ExecMode:        in.ExecMode,
		LastLatencyMs:   in.LastLatencyMs,
		SelectedBackend: in.SelectedBackend,
		ConfigBackend:   in.ConfigBackend,
		EffectiveModel:  in.EffectiveModel,
		SubagentModel:   in.SubagentModel,
		ReaderModel:     in.ReaderModel,
		WriterModel:     in.WriterModel,
		ReaderEndpoint:  in.ReaderEndpoint,
		WriterEndpoint:  in.WriterEndpoint,
		RunningWriters:  list(in.RunningWriters),
		PromptNote:      in.PromptNote,
		Image:           in.Image,
		OracleLabel:     in.OracleLabel,
		OracleOn:        in.OracleOn,
		SearXngURL:      in.SearXngURL,
		MentionBase:     in.MentionBase,
		Endpoints:       list(in.Endpoints),
		Context: contextDTO{
			Limit:           in.ContextLimit.NCtx,
			Usable:          in.ContextLimit.Usable(),
			Used:            in.ContextUsed,
			Exact:           in.ContextExact,
			Source:          in.ContextLimit.Source,
			ModelUnresolved: in.ContextLimit.ModelUnresolved,
		},
		ConvLen:        in.ConvLen,
		TranscriptSize: in.TranscriptSize,
		WorkflowLabel:  in.WorkflowLabel,
		RawTools:       in.RawTools,
		ContextMode:    in.ContextMode,
		PromptMode:     in.PromptMode,
		MCPServers:     make([]mcpServerDTO, 0, len(in.MCPServers)),
		SearxngTools:   list(in.SearxngTools),
		Grounding:      make([]groundingDTO, 0, len(in.Grounding)),
		Costs:          costsDTO{Rows: []costRowDTO{}},
	}
	for _, s := range in.MCPServers {
		out.MCPServers = append(out.MCPServers, mcpServerDTO{Name: s.Name, Status: s.Status, Tools: s.ToolN})
	}
	for _, g := range in.Grounding {
		out.Grounding = append(out.Grounding, groundingDTO{Type: g.Type, Label: g.Label})
	}
	// Costs is a live, synchronised tracker; the wire gets a copy of its rows.
	total, rows := in.Costs.Snapshot()
	out.Costs.TotalUSD = total
	for _, r := range rows {
		out.Costs.Rows = append(out.Costs.Rows, costRowDTO{
			Source:           r.Source,
			Category:         r.Category,
			Calls:            r.Calls,
			InputTokens:      r.InputTok,
			OutputTokens:     r.OutputTok,
			CachedTokens:     r.CachedTok,
			CacheWriteTokens: r.CacheWriteTok,
			CostUSD:          r.CostUSD,
			EstimatedUSD:     r.EstimatedUSD,
			Priced:           r.Priced,
		})
	}
	return out
}

// buildEvent encodes one event for the wire. The payload is byte-identical to
// what the event log stores for the kind.
func buildEvent(ev event.Event) (eventParams, error) {
	payload, err := event.MarshalPayload(ev.Kind, ev.Payload)
	if err != nil {
		return eventParams{}, fmt.Errorf("stdio: %w", err)
	}
	class := "durable"
	if ev.Kind.Class() == event.ClassEphemeral {
		class = "ephemeral"
	}
	ts := ev.Ts
	if ts.IsZero() {
		// An event the pump raises itself (a failed subscription) has no time.
		ts = time.Now()
	}
	return eventParams{
		SessionID: string(ev.SessionID),
		Seq:       uint64(ev.Seq),
		Ts:        ts.UTC().Format(time.RFC3339Nano),
		Kind:      string(ev.Kind),
		Class:     class,
		Payload:   payload,
	}, nil
}
