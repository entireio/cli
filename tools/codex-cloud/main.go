// Command codex-cloud converts one private Cloud history snapshot into a
// redacted, partial Codex rollout. It never reads credentials or writes files.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/entireio/cli/cmd/entire/cli/agent/codex"
	"github.com/entireio/cli/cmd/entire/cli/checkpoint"
	"github.com/entireio/cli/cmd/entire/cli/strategy"
	"github.com/entireio/cli/redact"
)

type snapshot struct {
	PrivateItems int    `json:"private_items"`
	Version      int    `json:"version"`
	Thread       string `json:"thread"`
	Turns        []turn `json:"turns"`
	Items        []item `json:"items"`
	Omitted      int    `json:"omitted"`
}

type turn struct {
	ID    string `json:"id"`
	Start int64  `json:"start"`
	End   int64  `json:"end"`
}

type item struct {
	Variant   string   `json:"variant"`
	Started   *int64   `json:"started_ms"`
	Completed *int64   `json:"completed_ms"`
	ID        string   `json:"id"`
	Turn      string   `json:"turn"`
	Kind      string   `json:"kind"`
	Text      string   `json:"text"`
	Phase     string   `json:"phase"`
	Command   string   `json:"command"`
	Cwd       string   `json:"cwd"`
	Status    string   `json:"status"`
	Output    *string  `json:"output"`
	Exit      *int     `json:"exit"`
	Duration  *int64   `json:"duration_ms"`
	Files     []change `json:"files"`
}

type change struct {
	Path   string `json:"path"`
	Diff   string `json:"diff"`
	Action string `json:"action"`
	To     string `json:"to"`
}

type fields map[string]any

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: codex-cloud THREAD_UUID ABSOLUTE_CLOUD_REPO < snapshot")
		os.Exit(2)
	}
	if err := run(context.Background(), os.Stdin, os.Stdout, os.Args[1], os.Args[2]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, in io.Reader, out io.Writer, thread, root string) error {
	const maxBytes = 64 << 20
	data, err := io.ReadAll(io.LimitReader(in, maxBytes+1))
	if err != nil {
		return fmt.Errorf("reading Cloud history: %w", err)
	}
	if len(data) > maxBytes {
		return errors.New("oversized Cloud snapshot")
	}
	var s snapshot
	if err := json.Unmarshal(data, &s); err != nil {
		return fmt.Errorf("invalid Cloud snapshot: %w", err)
	}
	raw, err := convert(s, thread, root)
	if err != nil {
		return err
	}
	if err := strategy.EnsureRedactionConfigured(ctx); err != nil {
		return fmt.Errorf("configuring Cloud redaction: %w", err)
	}
	clean := codex.SanitizePortableTranscript(raw)
	safe, err := redact.JSONLBytes(checkpoint.DropImagesIfEnabled(ctx, clean))
	if err != nil {
		return fmt.Errorf("redacting Cloud history: %w", err)
	}
	if _, err = out.Write(safe.Bytes()); err != nil {
		return fmt.Errorf("writing Cloud rollout: %w", err)
	}
	fmt.Fprintf(os.Stderr, "Imported %d completed turns. Excluded %d private reasoning items. Unavailable item or input count: %d.\n", len(s.Turns), s.PrivateItems, s.Omitted)
	return nil
}

type rollout struct {
	bytes.Buffer

	err error
}

func (r *rollout) add(at int64, kind string, payload fields) {
	r.at(time.Unix(at, 0), kind, payload)
}

func itemTime(ms *int64, fallback int64) time.Time {
	if ms != nil && *ms > 0 {
		return time.UnixMilli(*ms)
	}
	return time.Unix(fallback, 0)
}

func (r *rollout) at(at time.Time, kind string, payload fields) {
	if r.err == nil {
		r.err = json.NewEncoder(&r.Buffer).Encode(fields{"timestamp": at.UTC().Format(time.RFC3339Nano), "type": kind, "payload": payload})
	}
}

func convert(s snapshot, thread, root string) ([]byte, error) {
	id, err := uuid.Parse(thread)
	if err != nil || id.String() != thread || s.Version != 1 || s.Thread != thread || len(s.Turns) == 0 {
		return nil, errors.New("unexpected Cloud version, identity or empty history")
	}
	if !path.IsAbs(root) || root == "/" || path.Clean(root) != root {
		return nil, errors.New("expected a canonical absolute Cloud repository path")
	}
	var r rollout
	r.add(s.Turns[0].Start, "session_meta", fields{"id": thread, "originator": codex.CloudHistoryOrigin, "entire_capture": fields{"partial": true, "timestamps": "native where available, otherwise turn boundary", "source": "codex-cloud-history"}})
	seen := make(map[string]bool)
	items := s.Items
	for _, t := range s.Turns {
		if t.ID == "" || seen[t.ID] || t.Start <= 0 || t.End < t.Start {
			return nil, errors.New("invalid or repeated Cloud turn")
		}
		seen[t.ID] = true
		if len(items) == 0 || items[0].Turn != t.ID || items[0].Kind != "user" {
			return nil, errors.New("missing Cloud prompt or unordered history")
		}
		r.add(t.Start, "event_msg", fields{"type": "task_started", "turn_id": t.ID})
		for len(items) > 0 && items[0].Turn == t.ID {
			i := items[0]
			items = items[1:]
			if i.Kind == "unavailable" && i.Variant != "" {
				r.at(itemTime(i.Started, t.Start), "event_msg", fields{"type": "entire_cloud_unavailable", "turn_id": t.ID, "variant": i.Variant})
				continue
			}
			if i.ID == "" || seen[i.ID] {
				return nil, errors.New("missing or duplicate item ID")
			}
			seen[i.ID] = true
			if err := r.appendItem(t, i, root); err != nil {
				return nil, err
			}
		}
		r.add(t.End, "event_msg", fields{"type": "task_complete", "turn_id": t.ID})
	}
	if len(items) > 0 {
		return nil, errors.New("orphaned Cloud items")
	}
	if r.err != nil {
		return nil, fmt.Errorf("encoding Cloud rollout: %w", r.err)
	}
	return r.Bytes(), nil
}

func (r *rollout) appendItem(t turn, i item, root string) error {
	start := itemTime(i.Started, t.Start)
	end := itemTime(i.Completed, t.End)
	switch i.Kind {
	case "user", "assistant":
		kind := "input_text"
		if i.Kind == "assistant" {
			kind = "output_text"
		}
		p := fields{"id": i.ID, "turn_id": t.ID, "type": "message", "role": i.Kind, "content": []fields{{"type": kind, "text": i.Text}}}
		if i.Phase != "" {
			p["phase"] = i.Phase
		}
		r.at(start, "response_item", p)
	case "command":
		if i.Command == "" || !terminal(i.Status) {
			return errors.New("incomplete command")
		}
		args, err := json.Marshal(fields{"cmd": i.Command, "workdir": i.Cwd})
		if err != nil {
			return fmt.Errorf("encoding command: %w", err)
		}
		r.at(start, "response_item", fields{"type": "function_call", "turn_id": t.ID, "call_id": i.ID, "name": "exec_command", "arguments": string(args)})
		r.at(end, "response_item", fields{"type": "function_call_output", "turn_id": t.ID, "call_id": i.ID, "output": i.Output, "exit_code": i.Exit, "status": i.Status, "duration_ms": i.Duration})
	case "patch":
		if !terminal(i.Status) || len(i.Files) == 0 {
			return errors.New("incomplete patch")
		}
		files, err := patchFiles(i.Files, root)
		if err != nil {
			return err
		}
		r.at(end, "event_msg", fields{"type": "item_completed", "turn_id": t.ID, "item": fields{"type": "FileChange", "id": i.ID, "status": i.Status, "changes": files}})
	default:
		return errors.New("unknown Cloud item")
	}
	return nil
}

func patchFiles(changes []change, root string) (fields, error) {
	files := fields{}
	for _, f := range changes {
		name, err := relative(root, f.Path)
		if err != nil {
			return nil, err
		}
		if files[name] != nil {
			return nil, errors.New("duplicate Cloud patch path")
		}
		switch f.Action {
		case "add", "delete", "update":
		default:
			return nil, errors.New("unknown patch operation")
		}
		changeData := fields{"type": f.Action, "diff": f.Diff}
		if f.To != "" {
			to, err := relative(root, f.To)
			if err != nil {
				return nil, err
			}
			changeData["move_path"] = to
		}
		files[name] = changeData
	}
	return files, nil
}

func relative(root, name string) (string, error) {
	rel := strings.TrimPrefix(name, root+"/")
	if !codex.ValidCloudPath(rel) {
		return "", errors.New("unsafe or out-of-repository Cloud file path")
	}
	return rel, nil
}

func terminal(status string) bool {
	return status == "completed" || status == "failed" || status == "declined"
}
