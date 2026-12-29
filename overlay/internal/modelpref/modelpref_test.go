package modelpref

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSaveLoadClearAndEffective(t *testing.T) {
	t.Setenv("GLEAN_MODEL_FILE", filepath.Join(t.TempDir(), "model.json"))
	t.Setenv("GLEAN_MODEL", "")
	t.Setenv("GLEAN_EFFORT", "")

	assert.Equal(t, "", Effective().Model, "missing file means Auto")
	require.NoError(t, Save(Pref{Model: "M1", DisplayName: "Model One", Effort: "HIGH"}))
	p := Effective()
	assert.Equal(t, "M1", p.Model)
	assert.Equal(t, "HIGH", p.Effort)
	assert.Equal(t, "file", p.Source)
	assert.Equal(t, "Model One (M1) · effort high", p.Label())

	t.Setenv("GLEAN_EFFORT", "low")
	assert.Equal(t, "low", Effective().Effort, "GLEAN_EFFORT overrides the saved effort")

	t.Setenv("GLEAN_MODEL", "ENV_MODEL")
	assert.Equal(t, "ENV_MODEL", Effective().Model, "GLEAN_MODEL overrides the file")
	t.Setenv("GLEAN_MODEL", "auto")
	assert.Equal(t, "", Effective().Model)

	t.Setenv("GLEAN_MODEL", "")
	require.NoError(t, Clear())
	assert.Equal(t, "", Effective().Model)
	assert.NoError(t, Clear(), "clearing twice is fine")
	assert.Equal(t, "Auto (Glean picks the model)", Pref{}.Label())
	assert.True(t, IsAuto(" Default "))
}
