// Package modelpref stores the default chat model and reasoning effort, so a
// choice made with `glean model` or `/model` applies to every later chat until
// it is changed.
package modelpref

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Pref is a saved model choice. An empty Model means Auto (Glean decides).
type Pref struct {
	Model       string    `json:"model,omitempty"`
	DisplayName string    `json:"display_name,omitempty"`
	Effort      string    `json:"effort,omitempty"`
	UpdatedAt   time.Time `json:"updated_at,omitempty"`
	// Source is set by Effective: "env", "file", or "" for Auto. Not saved.
	Source string `json:"-"`
}

// Label renders the choice for display.
func (p Pref) Label() string {
	if p.Model == "" {
		return "Auto (Glean picks the model)"
	}
	name := p.Model
	if p.DisplayName != "" {
		name = p.DisplayName + " (" + p.Model + ")"
	}
	if p.Effort != "" {
		name += " · effort " + strings.ToLower(p.Effort)
	} else {
		name += " · default effort"
	}
	return name
}

// Path returns ~/.glean/model.json, or $GLEAN_MODEL_FILE when set.
func Path() (string, error) {
	if p := os.Getenv("GLEAN_MODEL_FILE"); p != "" {
		return p, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".glean", "model.json"), nil
}

// Load reads the saved choice. A missing file means Auto.
func Load() (Pref, error) {
	var p Pref
	path, err := Path()
	if err != nil {
		return p, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return p, nil
	}
	if err != nil {
		return p, err
	}
	if err := json.Unmarshal(data, &p); err != nil {
		return Pref{}, err
	}
	return p, nil
}

// Save writes the choice.
func Save(p Pref) error {
	path, err := Path()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	p.Source = ""
	p.UpdatedAt = time.Now().UTC()
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o600)
}

// Clear resets to Auto.
func Clear() error {
	path, err := Path()
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Effective returns the choice in force: GLEAN_MODEL (with GLEAN_EFFORT)
// overrides the saved file; GLEAN_EFFORT alone overrides the saved effort.
func Effective() Pref {
	if m := strings.TrimSpace(os.Getenv("GLEAN_MODEL")); m != "" {
		if isAuto(m) {
			return Pref{}
		}
		return Pref{Model: m, Effort: strings.TrimSpace(os.Getenv("GLEAN_EFFORT")), Source: "env"}
	}
	p, err := Load()
	if err != nil || p.Model == "" {
		return Pref{}
	}
	p.Source = "file"
	if e := strings.TrimSpace(os.Getenv("GLEAN_EFFORT")); e != "" {
		p.Effort = e
	}
	return p
}

// IsAuto reports whether s asks for Glean's default model.
func IsAuto(s string) bool { return isAuto(s) }

func isAuto(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "auto", "default", "clear", "none", "reset":
		return true
	}
	return false
}
