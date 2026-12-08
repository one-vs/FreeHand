package agent

import (
	"bytes"
	"encoding/json"
	"path/filepath"

	"github.com/one-vs/freehand-go/internal/provider"
	"github.com/tidwall/gjson"
)

// TrainRecord is one line of log/train.jsonl: one message as it was appended to
// the chain. Fields that do not apply are null.
type TrainRecord struct {
	Turn  int    `json:"turn"`
	Chain int    `json:"chain"`
	Role  string `json:"role"`
	// Content is the message content; for a tool message it is the filtered
	// output the model saw.
	Content    json.RawMessage `json:"content"`
	ToolCalls  json.RawMessage `json:"tool_calls"`
	ToolCallID json.RawMessage `json:"tool_call_id"`
	// LoraAdapter is the adapter the request named.
	LoraAdapter *string `json:"lora_adapter"`
	// LatencyMS and Usage belong to the response that produced an assistant
	// message.
	LatencyMS *int64          `json:"latency_ms"`
	Usage     json.RawMessage `json:"usage"`
}

// writeTrain appends the items not yet written; assistant items get resp's
// latency and usage.
func (a *Agent) writeTrain(resp *provider.Response) {
	if !a.Profile.TrainLog {
		return
	}
	a.writeTrainFrom(a.trainLogged, resp)
}

func (a *Agent) writeTrainFrom(from int, resp *provider.Response) {
	from = max(0, min(from, len(a.items)))
	if from >= len(a.items) {
		a.trainLogged = len(a.items)
		return
	}
	var lora *string
	if l := a.LoraAdapter; l != "" {
		lora = &l
	} else if l := a.cfg.String("lora_adapter"); l != "" {
		lora = &l
	}
	var buf bytes.Buffer
	for _, it := range a.items[from:] {
		g := gjson.ParseBytes(it)
		role := g.Get("role").String()
		if role == "" {
			role = g.Get("type").String()
		}
		rec := TrainRecord{Turn: a.turn(), Chain: a.Chain(), Role: role, LoraAdapter: lora,
			Content: rawOrNil(g.Get("content")), ToolCalls: rawOrNil(g.Get("tool_calls")),
			ToolCallID: rawOrNil(g.Get("tool_call_id"))}
		if role == "function_call_output" {
			rec.Content = rawOrNil(g.Get("output"))
			rec.ToolCallID = rawOrNil(g.Get("call_id"))
		}
		if resp != nil && (role == "assistant" || role == "function_call") {
			ms := resp.Latency.Milliseconds()
			rec.LatencyMS = &ms
			rec.Usage = usageObj(resp.Usage).rawMsg()
		}
		line, err := json.Marshal(rec)
		if err != nil {
			continue
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	a.trainLogged = len(a.items)
	_ = appendText(filepath.Join(a.session.LogDir(), "train.jsonl"), buf.String())
}

func rawOrNil(r gjson.Result) json.RawMessage {
	if !r.Exists() {
		return nil
	}
	return json.RawMessage(r.Raw)
}
