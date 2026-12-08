package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/one-vs/freehand-go/internal/modelmeta"
	"github.com/one-vs/freehand-go/internal/provider"
	"github.com/one-vs/freehand-go/internal/tool"
	"github.com/one-vs/freehand-go/internal/transcript"
	"github.com/tidwall/gjson"
)

// Checkpoint texts the model sees.
const (
	// CheckpointRequest is appended to the chain to ask for the summary.
	CheckpointRequest = "[harness] Checkpoint: the conversation is about to be restarted from your summary; " +
		"nothing else of it will be kept in your context. Do not call a tool. Reply with the summary only, " +
		"in at most %d words, using exactly these sections:\n" +
		"## Goal\nthe task as the person stated it, with every requirement still open\n" +
		"## Done\nwhat is finished and verified, and what was tried and failed\n" +
		"## Files\nthe files and commands that matter, with one line on each\n" +
		"## Next step\nthe one thing to do next"
	// CheckpointPrefix starts the summary message of a new chain.
	CheckpointPrefix = "[harness] Checkpoint %d: the conversation so far was archived as %s in the session " +
		"directory and replaced by this summary of it. Continue the task from here.\n\n"
	checkpointWords = 600
)

// checkpointSections are the headings a summary must have.
var checkpointSections = []string{"## Goal", "## Done", "## Files", "## Next step"}

// selectProfile picks the profile from the session config when none was given,
// and builds the bash output filter of the profile.
func (a *Agent) selectProfile() {
	if a.Profile.Name == "" && !a.Profile.AppendOnly && !a.Profile.StaticPrompt && a.Profile.Checkpoint == nil {
		name := a.cfg.String("profile")
		p, ok := ProfileByName(name)
		if !ok {
			a.notes = append(a.notes, fmt.Sprintf("[harness] config.json names an unknown profile %q; the cloud profile is used.", name))
		}
		a.Profile = p
	}
	a.filter = nil
	of := a.cfg.Get("output_filter")
	if !a.Profile.filters() && !(of.Exists() && of.Type != gjson.Null) {
		return
	}
	c := a.Profile.Filter
	if !a.Profile.filters() {
		c = tool.DefaultFilterConfig(a.Profile.filterProfile())
	}
	if of.IsObject() {
		base, _ := json.Marshal(c)
		merged, err := tool.ParseFilterConfig(base, a.Profile.filterProfile())
		if err == nil {
			merged, err = parseFilterOver(merged, []byte(of.Raw))
		}
		if err != nil {
			a.notes = append(a.notes, fmt.Sprintf("[harness] config.json output_filter is not valid (%v); the default filter is used.", err))
		} else {
			c = merged
		}
	}
	f, err := tool.NewOutputFilter(c)
	if err != nil {
		a.notes = append(a.notes, fmt.Sprintf("[harness] the output filter could not be built (%v); the default filter is used.", err))
		return
	}
	a.filter = f
}

// parseFilterOver applies the JSON object raw over c.
func parseFilterOver(c tool.FilterConfig, raw []byte) (tool.FilterConfig, error) {
	if err := json.Unmarshal(raw, &c); err != nil {
		return c, fmt.Errorf("output_filter: %w", err)
	}
	return c, nil
}

// contextWindow is the model's context window: the config's context_window, else
// the checkpoint policy's Window, else the model catalog's; 0 when unknown.
func (a *Agent) contextWindow() int64 {
	if w := a.cfg.Get("context_window"); w.Type == gjson.Number && w.Int() > 0 {
		return w.Int()
	}
	if cp := a.Profile.Checkpoint; cp != nil && cp.Window > 0 {
		return cp.Window
	}
	return modelmeta.Lookup(a.cfg.String("model")).ContextWindow
}

// checkpointDue reports whether a response that read inputTokens reached the
// checkpoint threshold.
func (a *Agent) checkpointDue(inputTokens int64) bool {
	cp := a.Profile.Checkpoint
	if cp == nil || cp.Ratio <= 0 {
		return false
	}
	w := a.contextWindow()
	return w > 0 && float64(inputTokens) >= cp.Ratio*float64(w)
}

// Chain is the index of the current chain: 0 until the first checkpoint.
func (a *Agent) Chain() int { return int(a.mInt("chain")) }

func (a *Agent) kvExhaustedText() string {
	if a.Profile.Checkpoint == nil {
		return "the engine's KV cache is exhausted (HTTP 507) and this profile makes no checkpoints"
	}
	return "the engine's KV cache is still exhausted (HTTP 507) right after a checkpoint; " +
		"lower the load on the engine or give it a larger KV cache"
}

func (a *Agent) noAdapterText(err error) string {
	detail := err.Error()
	var me *provider.ModelError
	if errors.As(err, &me) {
		detail = me.Body
	}
	return detail + "; check lora_adapter in config.json or load the adapter into the engine"
}

// checkpoint restarts the history from a summary: the summary request is appended
// to the chain, the reply is taken, the chain is archived as transcript.<n>.json
// in the session directory (n is the chain's index), and the new chain is the
// shared prefix followed by the summary. A summary that cannot be made is
// replaced by a note pointing at the archive.
func (a *Agent) checkpoint(ctx context.Context, reason string) error {
	cp := a.Profile.Checkpoint
	maxChars := cp.MaxSummaryChars
	if maxChars <= 0 {
		maxChars = 8000
	}
	maxTokens := cp.MaxSummaryTokens
	if maxTokens <= 0 {
		maxTokens = 2048
	}
	n := a.mInt("chain")
	before := a.mInt("last_context_tokens")
	original := append(transcript.Items(nil), a.items...)
	request := userItem(a.format, []json.RawMessage{textPart(fmt.Sprintf(CheckpointRequest, checkpointWords))})
	asked := append(append(transcript.Items(nil), original...), request)
	a.observe("checkpoint_start", newObj("tokens_before", before, "reason", reason, "chain", n))

	summary, failure, reply, resp, err := a.checkpointSummary(ctx, asked, maxTokens)
	if err != nil {
		return err
	}
	archived := asked
	if reply != nil {
		archived = append(append(transcript.Items(nil), asked...), reply...)
	}
	name := fmt.Sprintf("transcript.%d.json", n)
	archive := filepath.Join(a.Dir, name)
	if _, _, err := transcript.Save(archive, archived); err != nil {
		return err
	}
	var missing []any
	if failure == "" {
		for _, sec := range checkpointSections {
			if !strings.Contains(summary, sec) {
				missing = append(missing, sec)
			}
		}
		summary = clipRunes(summary, maxChars)
	} else {
		summary = a.fallbackSummary(original, failure, name)
	}
	// The summary exchange belongs to the archived chain in the training log.
	if a.Profile.TrainLog {
		a.items = original
		a.writeTrain(nil)
		a.items = archived
		a.writeTrainFrom(len(original), resp)
	}
	msg := userItem(a.format, []json.RawMessage{textPart(fmt.Sprintf(CheckpointPrefix, n+1, name) + summary)})
	next := append(append(transcript.Items(nil), a.Prefix...), msg)
	if a.trace != nil {
		a.trace.Edit(a.turn(), "checkpoint", original, next)
	}
	a.items = next
	a.trainLogged = len(a.Prefix)
	if r, ok := a.prov.(interface{ ResetCachePoints() }); ok {
		r.ResetCachePoints()
	}
	a.meta.set("chain", n+1)
	a.mAdd("checkpoints", 1)
	a.meta.del("compaction_usage")
	a.meta.set("last_context_tokens", before)
	est := a.contextTokens()
	a.contextEst = &est
	a.checkpointed = true
	if err := a.saveBoth(); err != nil {
		return err
	}
	var fail any
	if failure != "" {
		fail = failure
	}
	if missing == nil {
		missing = []any{}
	}
	a.journal("checkpoint", "reason", reason, "tokens_before", before, "window", a.contextWindow(),
		"chain", n+1, "archive", archive, "old_items", int64(len(original)), "new_items", int64(len(next)),
		"summary_chars", int64(len([]rune(summary))), "missing_sections", missing, "failure", fail)
	a.observe("checkpoint", newObj("reason", reason, "tokens_before", before, "chain", n+1, "archive", archive,
		"old_items", int64(len(original)), "new_items", int64(len(next)), "failure", fail))
	a.log(fmt.Sprintf("checkpoint (%s): chain %d archived as %s, %d -> %d items", reason, n, name, len(original), len(next)))
	return nil
}

// checkpointSummary asks the model for the summary with the session's own prompt
// and tools, so the request extends the cached prefix. failure is set when no
// usable summary came back; err only for cancellation.
func (a *Agent) checkpointSummary(ctx context.Context, asked transcript.Items, maxTokens int64) (
	summary, failure string, reply transcript.Items, resp *provider.Response, err error) {
	scfg := a.cfg.Clone()
	_ = scfg.Set("max_output_tokens", maxTokens)
	a.checkpointing = true
	defer func() { a.checkpointing = false }()
	resp, cerr := a.callModel(ctx, &summaryCall{prov: a.prov, items: asked, cfg: scfg, sameRequest: true})
	if cerr != nil {
		if ctx.Err() != nil {
			return "", "", nil, nil, ctx.Err()
		}
		var me *provider.ModelError
		if errors.As(cerr, &me) {
			return "", a.FailureText(me), nil, nil, nil
		}
		return "", cerr.Error(), nil, nil, nil
	}
	a.accountResponse(resp, a.chain)
	items, _, text := a.prov.Digest(resp, false)
	if resp.Refusal != nil || trimSpace(text) == "" {
		return "", "the summary was empty or refused", items, resp, nil
	}
	return trimSpace(text), "", items, resp, nil
}

// fallbackSummary stands in for a summary that could not be made: the task as
// first stated and where the archived conversation is.
func (a *Agent) fallbackSummary(items transcript.Items, failure, archive string) string {
	task := ""
	for _, it := range items[min(len(a.Prefix), len(items)):] {
		n := mustNode(it)
		if n.get("role").str() == "user" {
			if task = trimSpace(contentText(n.get("content"))); task != "" {
				break
			}
		}
	}
	return fmt.Sprintf("No summary could be made (%s). The task as first stated:\n\n%s\n\n"+
		"Read the last messages of %s with the shell tool to see where the work stopped.",
		failure, clipRunes(task, 4000), archive)
}
