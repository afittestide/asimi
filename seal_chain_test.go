package main

import (
	"testing"
	"time"

	"github.com/afittestide/asimi/storage"
	"github.com/stretchr/testify/assert"
)

func TestRenderSealChain_AllSealsGranted(t *testing.T) {
	seals := []storage.Seal{
		{MinisterID: "judge", Realm: "earth", SealID: "j1"},
		{MinisterID: "chancellor", Realm: "earth", SealID: "c2"},
		{MinisterID: "ruler", Realm: "earth", SealID: "r3"},
	}
	output := renderSealChain(seals, 80)
	assert.Contains(t, output, "Judge")
	assert.Contains(t, output, "Chancellor")
	assert.Contains(t, output, "Ruler")
	// All sealed → all show ✓
	assert.Contains(t, output, glyphCheck.fancy)
	assert.NotContains(t, output, glyphNoSeal.fancy)
}

func TestRenderSealChain_NoSealsGranted(t *testing.T) {
	output := renderSealChain(nil, 80)
	// None sealed → all show the unsealed mark
	assert.Contains(t, output, glyphNoSeal.fancy)
	assert.Contains(t, output, "Judge")
	assert.Contains(t, output, "Chancellor")
	assert.Contains(t, output, "Ruler")
}

func TestRenderSealChain_PartialSeals(t *testing.T) {
	seals := []storage.Seal{
		{MinisterID: "judge", Realm: "earth", SealID: "j1"},
	}
	output := renderSealChain(seals, 80)
	// Judge sealed, Chancellor and Ruler not
	assert.Contains(t, output, glyphCheck.fancy)
	assert.Contains(t, output, glyphNoSeal.fancy)
	assert.Contains(t, output, "Judge")
	assert.Contains(t, output, "Chancellor")
	assert.Contains(t, output, "Ruler")
}

func TestRenderSealChain_StaleSealRendersUngranted(t *testing.T) {
	staleAt := time.Now()
	seals := []storage.Seal{
		{MinisterID: "judge", Realm: "earth", SealID: "j1"},
		{MinisterID: "chancellor", Realm: "earth", SealID: "c2"},
		{MinisterID: "ruler", Realm: "earth", SealID: "r3", StaleAt: &staleAt},
	}
	output := renderSealChain(seals, 80)
	assert.Contains(t, output, "["+glyphCheck.fancy+" Judge]")
	assert.Contains(t, output, "["+glyphCheck.fancy+" Chancellor]")
	assert.Contains(t, output, "["+glyphNoSeal.fancy+" Ruler]")
	// The tombstone must not be badged as live.
	assert.NotContains(t, output, "["+glyphCheck.fancy+" Ruler]")
}

func TestRenderSealChain_IgnoresIntentSeals(t *testing.T) {
	seals := []storage.Seal{
		{MinisterID: "chancellor", Realm: "intent", SealID: "ci1"},
		{MinisterID: "ruler", Realm: "intent", SealID: "ri1"},
	}
	output := renderSealChain(seals, 80)
	assert.Contains(t, output, "["+glyphNoSeal.fancy+" Judge]")
	assert.Contains(t, output, "["+glyphNoSeal.fancy+" Chancellor]")
	assert.Contains(t, output, "["+glyphNoSeal.fancy+" Ruler]")
	assert.NotContains(t, output, glyphCheck.fancy)
}

// TestRenderSealChain_PlainModeASCII pins that with ui.fancy off the seal
// chain renders ASCII only: the granted mark and the unsealed mark both come
// from the table's plain column, while the labels stay as they are.
func TestRenderSealChain_PlainModeASCII(t *testing.T) {
	defer SetFancy(true)
	SetFancy(false)

	seals := []storage.Seal{
		{MinisterID: "judge", Realm: "earth", SealID: "j1"},
	}
	output := renderSealChain(seals, 80)
	assert.Contains(t, output, "["+glyphCheck.plain+" Judge]")
	assert.Contains(t, output, "["+glyphNoSeal.plain+" Chancellor]")
	assert.Contains(t, output, "["+glyphNoSeal.plain+" Ruler]")
	for _, r := range output {
		if r >= 128 {
			t.Errorf("plain-mode seal chain contains non-ASCII rune %q (U+%04X)\noutput:\n%s", r, r, output)
		}
	}

	SetFancy(true)
	fancy := renderSealChain(seals, 80)
	assert.Contains(t, fancy, "["+glyphCheck.fancy+" Judge]")
}
