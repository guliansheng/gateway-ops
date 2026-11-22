package storage

import (
	"strings"
	"testing"
)

func selectedNewAccountProfiles() NewAccountTestsConfig {
	c := DefaultNewAccountTestsConfig()
	c.DegradationEnabled, c.CacheEnabled = true, true
	openai := c.Profiles["openai"]
	openai.DegradationEnabled = true
	openai.Degradation.Model, openai.Degradation.JudgeModel, openai.Degradation.Protocol = "gpt-quality", "gpt-judge", "responses"
	c.Profiles["openai"] = openai
	anthropic := c.Profiles["anthropic"]
	anthropic.CacheEnabled = true
	anthropic.Cache.Model, anthropic.Cache.Protocol, anthropic.Cache.Rounds = "claude-cache", "anthropic", 5
	c.Profiles["anthropic"] = anthropic
	return c
}

func TestNewAccountProfilesIndependentFeatureSelections(t *testing.T) {
	c, err := NormalizeNewAccountTestsConfig(selectedNewAccountProfiles())
	if err != nil {
		t.Fatal(err)
	}
	gpt, claude := c.Profiles["openai"], c.Profiles["anthropic"]
	if !gpt.DegradationEnabled || gpt.CacheEnabled || claude.DegradationEnabled || !claude.CacheEnabled || gpt.Degradation.Model != "gpt-quality" || claude.Cache.Model != "claude-cache" || claude.Cache.Rounds != 5 {
		t.Fatalf("mixed selection changed: %+v", c)
	}
	if c.Degradation.Enabled || c.Degradation.Model != "" {
		t.Fatal("top-level compatibility template granted authority")
	}
	// Main switch and type checkbox are independently preserved, but require a
	// model only for the selected feature while its main switch is on.
	c.CacheEnabled = false
	p := c.Profiles["anthropic"]
	p.Cache.Model = ""
	c.Profiles["anthropic"] = p
	if _, err := NormalizeNewAccountTestsConfig(c); err != nil {
		t.Fatal(err)
	}
}

func TestNewAccountProfilesExplicitNeverFallsBackToLegacy(t *testing.T) {
	for _, profiles := range []map[string]NewAccountTestProfile{{}, {"openai": defaultNewAccountTestProfile()}, {"anthropic": defaultNewAccountTestProfile()}} {
		c := DefaultNewAccountTestsConfig()
		c.DegradationEnabled = true
		c.Degradation.Model = "gpt-legacy"
		c.Profiles = profiles
		if _, err := NormalizeNewAccountTestsConfig(c); err == nil {
			t.Fatal("explicit unselected profiles authorized legacy template")
		}
	}
	c := selectedNewAccountProfiles()
	delete(c.Profiles, "anthropic")
	c.CacheEnabled = false
	normalized, err := NormalizeNewAccountTestsConfig(c)
	if err != nil || len(normalized.Profiles) != 2 || normalized.Profiles["anthropic"].CacheEnabled || normalized.Profiles["anthropic"].DegradationEnabled {
		t.Fatalf("missing type not normalized disabled: %+v %v", normalized, err)
	}
}

func TestNewAccountProfilesLegacyMigrationNarrowsWithoutNewScope(t *testing.T) {
	c := DefaultNewAccountTestsConfig()
	c.Profiles = nil
	c.DegradationEnabled, c.CacheEnabled = true, true
	c.Degradation.Model, c.Degradation.Protocol = "gpt-quality", "responses"
	c.Cache.Model, c.Cache.Protocol, c.Cache.Rounds = "claude-cache", "anthropic", 4
	normalized, err := NormalizeNewAccountTestsConfig(c)
	if err != nil {
		t.Fatal(err)
	}
	if !normalized.Profiles["openai"].DegradationEnabled || normalized.Profiles["openai"].CacheEnabled || normalized.Profiles["anthropic"].DegradationEnabled || !normalized.Profiles["anthropic"].CacheEnabled {
		t.Fatalf("legacy scope expanded: %+v", normalized)
	}
	c.Cache.Model, c.Cache.Protocol = "alias", "auto"
	normalized, err = NormalizeNewAccountTestsConfig(c)
	if err != nil || !normalized.Profiles["openai"].CacheEnabled || !normalized.Profiles["anthropic"].CacheEnabled {
		t.Fatalf("ambiguous old API-key scope lost: %+v %v", normalized, err)
	}
}

func TestNewAccountProfilesRejectUnsafeEvenUnusedTemplates(t *testing.T) {
	for _, name := range []string{"unknown-type", "gpt-anthropic-protocol", "claude-chat-protocol", "missing-model", "judge-control", "model-control", "model-length", "invalid-utf8", "rounds", "unused-effort", "unused-protocol"} {
		t.Run(name, func(t *testing.T) {
			c := selectedNewAccountProfiles()
			p := c.Profiles["openai"]
			a := c.Profiles["anthropic"]
			switch name {
			case "unknown-type":
				c.Profiles["gemini"] = p
			case "gpt-anthropic-protocol":
				p.Degradation.Protocol = "anthropic"
			case "claude-chat-protocol":
				a.Cache.Protocol = "chat"
			case "missing-model":
				p.Degradation.Model = ""
			case "judge-control":
				p.Degradation.JudgeModel = "bad\njudge"
			case "model-control":
				a.Cache.Model = "bad\tmodel"
			case "model-length":
				p.Degradation.Model = strings.Repeat("界", 86)
			case "invalid-utf8":
				p.Degradation.Model = string([]byte{0xff})
			case "rounds":
				a.Cache.Rounds = 6
			case "unused-effort":
				a.Degradation.Effort = "invalid"
			case "unused-protocol":
				p.Cache.Protocol = "anthropic"
			}
			c.Profiles["openai"], c.Profiles["anthropic"] = p, a
			if _, err := NormalizeNewAccountTestsConfig(c); err == nil {
				t.Fatal("unsafe template accepted")
			}
		})
	}
}
