package remote

import (
	"bytes"
	"encoding/json"
	"errors"
	"image/png"
	"io"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

type Screen struct {
	Page           string `json:"page"`
	Width          int    `json:"width"`
	Height         int    `json:"height"`
	Focus          string `json:"focus"`
	SessionID      string `json:"session_id"`
	HistoryCursor  string `json:"history_cursor,omitempty"`
	PermissionMode string `json:"permission_mode"`
	Sandbox        bool   `json:"sandbox"`
	Busy           bool   `json:"busy"`
	SupportsImages bool   `json:"supports_images"`
	AgentName      string `json:"agent_name,omitempty"`
	ModelName      string `json:"model_name,omitempty"`
	ModelProvider  string `json:"model_provider,omitempty"`
	ModelVariant   string `json:"model_variant,omitempty"`
	ModelLocked    bool   `json:"model_locked,omitempty"`
	ModelNotice    string `json:"model_notice,omitempty"`
}

type TurnStatus struct {
	Usage      string `json:"usage,omitempty"`
	Cost       string `json:"cost,omitempty"`
	Elapsed    string `json:"elapsed,omitempty"`
	Queued     int    `json:"queued,omitempty"`
	TodosDone  int    `json:"todos_done,omitempty"`
	TodosTotal int    `json:"todos_total,omitempty"`
	Escape     string `json:"escape,omitempty"`
}

type SessionDetails struct {
	Open        bool             `json:"open"`
	Project     string           `json:"project,omitempty"`
	Version     string           `json:"version,omitempty"`
	Todos       []Todo           `json:"todos,omitempty"`
	TodosTotal  int              `json:"todos_total,omitempty"`
	Files       []ChangedFile    `json:"files,omitempty"`
	FilesTotal  int              `json:"files_total,omitempty"`
	LSP         []LanguageServer `json:"lsp,omitempty"`
	LSPTotal    int              `json:"lsp_total,omitempty"`
	MCP         []MCPServer      `json:"mcp,omitempty"`
	MCPTotal    int              `json:"mcp_total,omitempty"`
	Skills      []Skill          `json:"skills,omitempty"`
	SkillsTotal int              `json:"skills_total,omitempty"`
}

type Todo struct {
	Text   string `json:"text"`
	Status string `json:"status"`
}

type ChangedFile struct {
	Path    string `json:"path"`
	Added   int    `json:"added"`
	Removed int    `json:"removed"`
}

type LanguageServer struct {
	Name     string `json:"name"`
	State    string `json:"state"`
	Errors   int    `json:"errors"`
	Warnings int    `json:"warnings"`
}

type MCPServer struct {
	Name      string `json:"name"`
	State     string `json:"state"`
	Tools     int    `json:"tools"`
	Prompts   int    `json:"prompts"`
	Resources int    `json:"resources"`
}

type Skill struct {
	Name  string `json:"name"`
	State string `json:"state"`
}

type Notice struct {
	Level   string `json:"level,omitempty"`
	Text    string `json:"text,omitempty"`
	Pending bool   `json:"pending,omitempty"`
}

type Editor struct {
	Draft           string   `json:"draft"`
	Line            int      `json:"line"`
	Column          int      `json:"column"`
	ShellMode       bool     `json:"shell_mode"`
	AttachmentCount int      `json:"attachment_count"`
	Attachments     []string `json:"attachments,omitempty"`
}

type Event struct {
	Seq     uint64  `json:"seq"`
	Kind    string  `json:"kind"`
	Payload Changes `json:"payload"`
}

type Changes struct {
	Paused       bool            `json:"paused,omitempty"`
	Screen       *Screen         `json:"screen,omitempty"`
	Activity     *string         `json:"activity,omitempty"`
	SessionTitle *string         `json:"session_title,omitempty"`
	Turn         *TurnStatus     `json:"turn,omitempty"`
	Details      *SessionDetails `json:"details,omitempty"`
	Notice       *Notice         `json:"notice,omitempty"`
	Editor       *Editor         `json:"editor,omitempty"`
	Viewport     *Viewport       `json:"viewport,omitempty"`
	History      *History        `json:"history,omitempty"`
	Panel        *Panel          `json:"panel,omitempty"`
	Input        *Controls       `json:"input,omitempty"`
}

type Input struct {
	Kind    string   `json:"kind"`
	Payload Controls `json:"payload"`
}

const maxPasteBytes = 5 << 20

type Controls struct {
	HistoryCursor string `json:"history_cursor,omitempty"`
	Key           string `json:"key,omitempty"`
	RequestID     string `json:"request_id,omitempty"`
	OptionID      string `json:"option_id,omitempty"`
	Text          string `json:"text,omitempty"`
	NoText        bool   `json:"no_text,omitempty"`
	BaseCode      rune   `json:"base_code,omitempty"`
	ShiftedCode   rune   `json:"shifted_code,omitempty"`
	Repeat        bool   `json:"repeat,omitempty"`
	Ctrl          bool   `json:"ctrl,omitempty"`
	Shift         bool   `json:"shift,omitempty"`
	Alt           bool   `json:"alt,omitempty"`
	Meta          bool   `json:"meta,omitempty"`
	Hyper         bool   `json:"hyper,omitempty"`
	Super         bool   `json:"super,omitempty"`
	CapsLock      bool   `json:"caps_lock,omitempty"`
	NumLock       bool   `json:"num_lock,omitempty"`
	ScrollLock    bool   `json:"scroll_lock,omitempty"`
	Button        string `json:"button,omitempty"`
	X             int    `json:"x,omitempty"`
	Y             int    `json:"y,omitempty"`
	PNG           []byte `json:"png,omitempty"`
}

func decodeInput(data []byte) (Input, error) {
	// NOTE: Detect null cursors without copying large paste payloads.
	var packet struct {
		Kind    string `json:"kind"`
		Payload struct {
			Controls
			Cursor json.RawMessage `json:"history_cursor"`
		} `json:"payload"`
	}
	invalid := errors.New("invalid remote input")
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if !utf8.Valid(data) || d.Decode(&packet) != nil || d.Decode(new(any)) != io.EOF {
		return Input{}, invalid
	}
	in := Input{Kind: packet.Kind, Payload: packet.Payload.Controls}
	if packet.Payload.Cursor != nil {
		// NOTE: Even zero-valued input fields must be absent from a request.
		var request struct {
			Kind    string `json:"kind"`
			Payload struct {
				Cursor string `json:"history_cursor"`
			} `json:"payload"`
		}
		d = json.NewDecoder(bytes.NewReader(data))
		d.DisallowUnknownFields()
		if in.Kind != "history" || d.Decode(&request) != nil {
			return Input{}, invalid
		}
		in.Payload.HistoryCursor = request.Payload.Cursor
	}
	if !in.valid() {
		return Input{}, invalid
	}
	return in, nil
}

func (in Input) valid() bool {
	p := in.Payload
	if p.HistoryCursor != "" && in.Kind != "history" {
		return false
	}
	if p.RequestID != "" || p.OptionID != "" {
		if in.Kind != "key" || p.RequestID == "" || len(p.RequestID) > 512 || len(p.OptionID) > 512 {
			return false
		}
	}
	hasKey := p.Key != "" || p.Repeat || p.NoText || p.BaseCode != 0 || p.ShiftedCode != 0
	hasMouse := p.Button != "" || p.X != 0 || p.Y != 0
	if in.Kind == "paste" || in.Kind == "history" {
		if hasKey || hasMouse || p.Ctrl || p.Alt || p.Shift || p.Meta || p.Hyper || p.Super || p.CapsLock || p.NumLock || p.ScrollLock {
			return false
		}
		if in.Kind == "history" {
			const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
			return p.Text == "" && p.PNG == nil && p.HistoryCursor != "" && len(p.HistoryCursor) <= 128 &&
				strings.Trim(p.HistoryCursor, alphabet) == ""
		}
		if p.PNG == nil {
			return p.Text != "" && len(p.Text) <= maxPasteBytes && !strings.ContainsRune(p.Text, 0)
		}
		if p.Text != "" || len(p.PNG) > maxPasteBytes {
			return false
		}
		_, err := png.DecodeConfig(bytes.NewReader(p.PNG))
		return err == nil
	}
	if p.PNG != nil {
		return false
	}
	if in.Kind == "key" || in.Kind == "key_release" {
		return !hasMouse && p.validKey()
	}
	if hasKey || p.Text != "" || p.X < 0 || p.Y < 0 || p.X > 65535 || p.Y > 65535 {
		return false
	}
	switch in.Kind {
	case "wheel":
		return p.Button == "up" || p.Button == "down" || p.Button == "left" || p.Button == "right"
	case "motion", "click", "release":
		switch p.Button {
		case "left", "right", "middle", "backward", "forward", "button10", "button11":
			return true
		case "":
			return in.Kind != "click"
		}
	}
	return false
}

func (p Controls) validKey() bool {
	if p.BaseCode != 0 && !unicode.IsPrint(p.BaseCode) || p.ShiftedCode != 0 && !unicode.IsPrint(p.ShiftedCode) {
		return false
	}
	if len(p.Text) > 1024 || p.NoText && p.Text != "" || strings.IndexFunc(p.Text, unicode.IsControl) >= 0 {
		return false
	}
	r, n := utf8.DecodeRuneInString(p.Key)
	if n == len(p.Key) {
		return n > 0 && unicode.IsPrint(r)
	}
	switch p.Key {
	case "extended":
		return p.Text != ""
	case "insert", "kpinsert":
		return p.Text == "" || p.Shift
	case "space", "kpequal", "kpmul", "kpplus", "kpcomma", "kpminus", "kpperiod", "kpdiv", "kpsep",
		"kp0", "kp1", "kp2", "kp3", "kp4", "kp5", "kp6", "kp7", "kp8", "kp9":
		return true
	}
	if p.Text != "" {
		return false
	}
	switch p.Key {
	case "tab", "enter", "esc", "backspace", "delete", "home", "end", "pgup", "pgdown", "left", "right", "up", "down", "begin", "find", "select",
		"kpenter", "kpup", "kpdown", "kpleft", "kpright", "kppgup", "kppgdown", "kphome", "kpend", "kpdelete", "kpbegin",
		"capslock", "scrolllock", "numlock", "printscreen", "pause", "menu", "lowervol", "raisevol", "mute",
		"mediaplay", "mediapause", "mediaplaypause", "mediareverse", "mediastop", "mediafastforward", "mediarewind", "medianext", "mediaprev", "mediarecord",
		"leftshift", "leftalt", "leftctrl", "leftsuper", "lefthyper", "leftmeta", "rightshift", "rightalt", "rightctrl", "rightsuper", "righthyper", "rightmeta",
		"isolevel3shift", "isolevel5shift":
		return true
	}
	if len(p.Key) < 2 || len(p.Key) > 3 || p.Key[0] != 'f' || p.Key[1] < '1' || p.Key[1] > '9' {
		return false
	}
	fn, err := strconv.Atoi(p.Key[1:])
	return err == nil && fn <= 63
}

func (e Event) weight() int {
	p := e.Payload
	n := 512 + len(e.Kind)
	if s := p.Screen; s != nil {
		n += len(s.SessionID) + len(s.HistoryCursor) + len(s.Page) + len(s.Focus) + len(s.PermissionMode)
		n += len(s.AgentName) + len(s.ModelName) + len(s.ModelProvider) + len(s.ModelVariant) + len(s.ModelNotice)
	}
	if a := p.Activity; a != nil {
		n += stringEntryWeight(*a)
	}
	if title := p.SessionTitle; title != nil {
		n += stringEntryWeight(*title)
	}
	if t := p.Turn; t != nil {
		n += 88 + len(t.Usage) + len(t.Cost) + len(t.Elapsed) + len(t.Escape)
	}
	if notice := p.Notice; notice != nil {
		n += 40 + len(notice.Text) + len(notice.Level)
	}
	if d := p.Details; d != nil {
		n += d.weight()
	}
	if d := p.Editor; d != nil {
		n += len(d.Draft) + stringsWeight(d.Attachments)
	}
	if i := p.Input; i != nil {
		n += len(i.Key) + len(i.Text) + len(i.Button) + len(i.PNG) + len(i.RequestID) + len(i.OptionID) + len(i.HistoryCursor)
	}
	if v := p.Viewport; v != nil {
		n += len(v.Selected) + stringsWeight(v.IDs)
		for _, item := range v.Items {
			n += item.Weight()
		}
	}
	if h := p.History; h != nil {
		n += 96 + len(h.Mode) + len(h.Cursor) + len(h.NextCursor) + stringsWeight(h.IDs)
		for _, item := range h.Items {
			n += item.Weight()
		}
	}
	if d := p.Panel; d != nil {
		n += len(d.ID) + len(d.Title) + len(d.Text) + len(d.Input) + len(d.RequestID)
		for _, o := range d.Options {
			n += 104 + len(o.ID) + len(o.Label) + len(o.Description) + len(o.Control) + len(o.UnavailableReason)
			if o.FieldIndex != nil {
				n += 8
			}
		}
		for _, f := range d.Fields {
			n += 48 + len(f.Label) + len(f.Value)
		}
	}
	return n
}

func (d *SessionDetails) weight() int {
	n := 200 + len(d.Project) + len(d.Version)
	for _, todo := range d.Todos {
		n += 32 + len(todo.Text) + len(todo.Status)
	}
	for _, file := range d.Files {
		n += 32 + len(file.Path)
	}
	for _, server := range d.LSP {
		n += 48 + len(server.Name) + len(server.State)
	}
	for _, server := range d.MCP {
		n += 56 + len(server.Name) + len(server.State)
	}
	for _, skill := range d.Skills {
		n += 32 + len(skill.Name) + len(skill.State)
	}
	return n
}

func stringEntryWeight(s string) int {
	return 16 + len(s)
}

func stringsWeight(names []string) int {
	n := 0
	for _, name := range names {
		n += stringEntryWeight(name)
	}
	return n
}

type Option struct {
	ID                string `json:"id,omitempty"`
	Label             string `json:"label"`
	Description       string `json:"description,omitempty"`
	Selected          bool   `json:"selected,omitempty"`
	Disabled          bool   `json:"disabled,omitempty"`
	UnavailableReason string `json:"unavailable_reason,omitempty"`
	Control           string `json:"control,omitempty"`
	FieldIndex        *int   `json:"field_index,omitempty"`
}

type Field struct {
	Label   string `json:"label"`
	Value   string `json:"value"`
	Focused bool   `json:"focused"`
	Cursor  int    `json:"cursor"`
}

type Panel struct {
	ID        string   `json:"id"`
	Title     string   `json:"title,omitempty"`
	Text      string   `json:"text,omitempty"`
	RequestID string   `json:"request_id,omitempty"`
	Input     string   `json:"input,omitempty"`
	Cursor    int      `json:"cursor"`
	Selected  int      `json:"selected"`
	Options   []Option `json:"options,omitempty"`
	Fields    []Field  `json:"fields,omitempty"`
	Loading   bool     `json:"loading,omitempty"`
}

type ChatItem struct {
	ID              string   `json:"id"`
	Version         uint64   `json:"version"`
	Role            string   `json:"role"`
	Text            string   `json:"text,omitempty"`
	Thinking        string   `json:"thinking,omitempty"`
	ThinkingSeconds int64    `json:"thinking_seconds,omitempty"`
	Tool            string   `json:"tool,omitempty"`
	Target          string   `json:"target,omitempty"`
	InputRewritten  bool     `json:"input_rewritten,omitempty"`
	Status          string   `json:"status,omitempty"`
	Attachments     []string `json:"attachments,omitempty"`
}

// NOTE: Queue and page budgets use the same estimate, not JSON length.
func (item ChatItem) Weight() int {
	n := 128 + len(item.ID) + len(item.Role) + len(item.Text) + len(item.Thinking) +
		len(item.Tool) + len(item.Target) + len(item.Status) + stringsWeight(item.Attachments)
	if item.ThinkingSeconds != 0 {
		n += 8
	}
	return n
}

func (item ChatItem) HistoryEntryWeight() int {
	return item.Weight() + stringEntryWeight(item.ID)
}

type History struct {
	Mode       string     `json:"mode"`
	Cursor     string     `json:"cursor"`
	NextCursor string     `json:"next_cursor,omitempty"`
	IDs        []string   `json:"ids"`
	Items      []ChatItem `json:"items,omitempty"`
}

type Viewport struct {
	Follow   bool       `json:"follow"`
	Selected string     `json:"selected"`
	Offset   int        `json:"offset"`
	IDs      []string   `json:"ids"`
	Items    []ChatItem `json:"items,omitempty"`
}
