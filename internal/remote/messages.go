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
	PermissionMode string `json:"permission_mode"`
	Sandbox        bool   `json:"sandbox"`
	Busy           bool   `json:"busy"`
	SupportsImages bool   `json:"supports_images"`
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
	Paused   bool      `json:"paused,omitempty"`
	Screen   *Screen   `json:"screen,omitempty"`
	Editor   *Editor   `json:"editor,omitempty"`
	Viewport *Viewport `json:"viewport,omitempty"`
	Panel    *Panel    `json:"panel,omitempty"`
	Input    *Controls `json:"input,omitempty"`
}

type Input struct {
	Kind    string   `json:"kind"`
	Payload Controls `json:"payload"`
}

const maxPasteBytes = 5 << 20

type Controls struct {
	Key         string `json:"key,omitempty"`
	RequestID   string `json:"request_id,omitempty"`
	OptionID    string `json:"option_id,omitempty"`
	Text        string `json:"text,omitempty"`
	NoText      bool   `json:"no_text,omitempty"`
	BaseCode    rune   `json:"base_code,omitempty"`
	ShiftedCode rune   `json:"shifted_code,omitempty"`
	Repeat      bool   `json:"repeat,omitempty"`
	Ctrl        bool   `json:"ctrl,omitempty"`
	Shift       bool   `json:"shift,omitempty"`
	Alt         bool   `json:"alt,omitempty"`
	Meta        bool   `json:"meta,omitempty"`
	Hyper       bool   `json:"hyper,omitempty"`
	Super       bool   `json:"super,omitempty"`
	CapsLock    bool   `json:"caps_lock,omitempty"`
	NumLock     bool   `json:"num_lock,omitempty"`
	ScrollLock  bool   `json:"scroll_lock,omitempty"`
	Button      string `json:"button,omitempty"`
	X           int    `json:"x,omitempty"`
	Y           int    `json:"y,omitempty"`
	PNG         []byte `json:"png,omitempty"`
}

func decodeInput(data []byte) (Input, error) {
	var in Input
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if utf8.Valid(data) && d.Decode(&in) == nil && d.Decode(new(any)) == io.EOF && in.valid() {
		return in, nil
	}
	return Input{}, errors.New("invalid remote input")
}

func (in Input) valid() bool {
	p := in.Payload
	if p.RequestID != "" || p.OptionID != "" {
		if in.Kind != "key" || p.RequestID == "" || len(p.RequestID) > 512 || len(p.OptionID) > 512 {
			return false
		}
	}
	hasKey := p.Key != "" || p.Repeat || p.NoText || p.BaseCode != 0 || p.ShiftedCode != 0
	hasMouse := p.Button != "" || p.X != 0 || p.Y != 0
	if in.Kind == "paste" {
		if hasKey || hasMouse || p.Ctrl || p.Alt || p.Shift || p.Meta || p.Hyper || p.Super || p.CapsLock || p.NumLock || p.ScrollLock {
			return false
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
		n += len(s.SessionID) + len(s.Page) + len(s.Focus) + len(s.PermissionMode)
	}
	if d := p.Editor; d != nil {
		n += len(d.Draft) + attachmentWeight(d.Attachments)
	}
	if i := p.Input; i != nil {
		n += len(i.Key) + len(i.Text) + len(i.Button) + len(i.PNG)
	}
	if v := p.Viewport; v != nil {
		n += len(v.Selected)
		for _, id := range v.IDs {
			n += 16 + len(id)
		}
		for _, item := range v.Items {
			n += 128 + len(item.ID) + len(item.Role) + len(item.Text) + len(item.Tool) + len(item.Status)
			n += attachmentWeight(item.Attachments)
		}
	}
	if d := p.Panel; d != nil {
		n += len(d.ID) + len(d.Title) + len(d.Text) + len(d.Input) + len(d.RequestID)
		for _, o := range d.Options {
			n += 64 + len(o.ID) + len(o.Label) + len(o.Description)
		}
		for _, f := range d.Fields {
			n += 48 + len(f.Label) + len(f.Value)
		}
	}
	return n
}

func attachmentWeight(names []string) int {
	n := 0
	for _, name := range names {
		n += 16 + len(name)
	}
	return n
}

type Option struct {
	ID          string `json:"id,omitempty"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	Selected    bool   `json:"selected,omitempty"`
	Disabled    bool   `json:"disabled,omitempty"`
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
}

type ChatItem struct {
	ID          string   `json:"id"`
	Version     uint64   `json:"version"`
	Role        string   `json:"role"`
	Text        string   `json:"text,omitempty"`
	Tool        string   `json:"tool,omitempty"`
	Status      string   `json:"status,omitempty"`
	Attachments []string `json:"attachments,omitempty"`
}

type Viewport struct {
	Follow   bool       `json:"follow"`
	Selected string     `json:"selected"`
	Offset   int        `json:"offset"`
	IDs      []string   `json:"ids"`
	Items    []ChatItem `json:"items,omitempty"`
}
