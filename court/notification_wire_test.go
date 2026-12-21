package court

import (
	"errors"
	"testing"
	"time"

	"github.com/vmihailenco/msgpack/v5"
)

func TestStreamChunkMsgRoundTrip(t *testing.T) {
	in := StreamChunkMsg{ChannelID: "ruling", Text: "hello world"}
	b, err := msgpack.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out StreamChunkMsg
	if err := msgpack.Unmarshal(b, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out != in {
		t.Fatalf("round trip: got %+v want %+v", out, in)
	}
}

// TestStreamChunkMsgRoundTripAttribution locks the ling attribution rider into
// the msgpack wire contract: both tokens must survive encoding unchanged and
// stay absent (empty) for unattributed chunks.
func TestStreamChunkMsgRoundTripAttribution(t *testing.T) {
	in := StreamChunkMsg{
		ChannelID:  "e994",
		Text:       "attributed",
		Reasoning:  "thinking",
		LingID:     "ling-123",
		MinisterID: "forge",
	}
	b, err := msgpack.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out StreamChunkMsg
	if err := msgpack.Unmarshal(b, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out != in {
		t.Fatalf("round trip: got %+v want %+v", out, in)
	}

	// Unattributed chunks keep the tokens empty over the wire.
	b, err = msgpack.Marshal(StreamChunkMsg{ChannelID: "forge", Text: "plain"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var plain StreamChunkMsg
	if err := msgpack.Unmarshal(b, &plain); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if plain.LingID != "" || plain.MinisterID != "" {
		t.Fatalf("unattributed chunk leaked attribution: %+v", plain)
	}
}

func TestStreamStartMsgRoundTrip(t *testing.T) {
	in := StreamStartMsg{ChannelID: "ruling", EdictID: 42}
	b, _ := msgpack.Marshal(in)
	var out StreamStartMsg
	_ = msgpack.Unmarshal(b, &out)
	if out != in {
		t.Fatalf("%+v != %+v", out, in)
	}
}

func TestStreamCompleteMsgRoundTrip(t *testing.T) {
	in := StreamCompleteMsg{ChannelID: "forge", LingID: "ling-1"}
	b, _ := msgpack.Marshal(in)
	var out StreamCompleteMsg
	_ = msgpack.Unmarshal(b, &out)
	if out != in {
		t.Fatalf("%+v != %+v", out, in)
	}
}

func TestStreamInterruptedMsgRoundTrip(t *testing.T) {
	in := StreamInterruptedMsg{ChannelID: "ruling", PartialContent: "partial"}
	b, _ := msgpack.Marshal(in)
	var out StreamInterruptedMsg
	_ = msgpack.Unmarshal(b, &out)
	if out != in {
		t.Fatalf("%+v != %+v", out, in)
	}
}

func TestStreamMaxTokensReachedMsgRoundTrip(t *testing.T) {
	in := StreamMaxTokensReachedMsg{ChannelID: "judge", Content: "the end"}
	b, _ := msgpack.Marshal(in)
	var out StreamMaxTokensReachedMsg
	_ = msgpack.Unmarshal(b, &out)
	if out != in {
		t.Fatalf("%+v != %+v", out, in)
	}
}

// TestStreamRetryWarnMsgRoundTrip locks StreamRetryWarnMsg into the msgpack
// wire contract: attempt, max, backoff, and the error string survive.
func TestStreamRetryWarnMsgRoundTrip(t *testing.T) {
	in := StreamRetryWarnMsg{
		ChannelID: "e1063",
		Attempt:   2,
		Max:       3,
		Backoff:   2 * time.Second,
		Err:       errors.New("read: connection reset by peer"),
		LingID:    "ling-1",
	}
	b, err := msgpack.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out StreamRetryWarnMsg
	if err := msgpack.Unmarshal(b, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out.ChannelID != in.ChannelID || out.Attempt != in.Attempt || out.Max != in.Max ||
		out.Backoff != in.Backoff || out.LingID != in.LingID {
		t.Fatalf("round trip: got %+v want %+v", out, in)
	}
	if out.Err == nil || out.Err.Error() != in.Err.Error() {
		t.Fatalf("round trip err: got %v want %v", out.Err, in.Err)
	}

	// Minimal message (no ling, no error) stays lossless on the wire.
	b, _ = msgpack.Marshal(StreamRetryWarnMsg{ChannelID: "forge"})
	var plain StreamRetryWarnMsg
	if err := msgpack.Unmarshal(b, &plain); err != nil {
		t.Fatalf("unmarshal plain: %v", err)
	}
	if plain.ChannelID != "forge" || plain.Err != nil {
		t.Fatalf("plain round trip leaked fields: %+v", plain)
	}
}

func TestStreamContextOverflowMsgRoundTrip(t *testing.T) {
	in := StreamContextOverflowMsg{ChannelID: "ruling", Window: 131072}
	b, err := msgpack.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out StreamContextOverflowMsg
	if err := msgpack.Unmarshal(b, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out != in {
		t.Fatalf("round trip: got %+v want %+v", out, in)
	}
}

func TestStreamContextOverflowMsgRoundTripUnknownWindow(t *testing.T) {
	in := StreamContextOverflowMsg{ChannelID: "forge"}
	b, _ := msgpack.Marshal(in)
	var out StreamContextOverflowMsg
	_ = msgpack.Unmarshal(b, &out)
	if out != in {
		t.Fatalf("round trip: got %+v want %+v", out, in)
	}
}

func TestStreamErrorMsgRoundTrip(t *testing.T) {
	in := StreamErrorMsg{ChannelID: "ruling", Err: errors.New("something broke")}
	b, err := msgpack.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out StreamErrorMsg
	if err := msgpack.Unmarshal(b, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out.ChannelID != in.ChannelID {
		t.Fatalf("channel: %q want %q", out.ChannelID, in.ChannelID)
	}
	if out.Err == nil || out.Err.Error() != in.Err.Error() {
		t.Fatalf("err: %v want %v", out.Err, in.Err)
	}
}

func TestStreamErrorMsgRoundTripNilErr(t *testing.T) {
	in := StreamErrorMsg{ChannelID: "forge"}
	b, _ := msgpack.Marshal(in)
	var out StreamErrorMsg
	_ = msgpack.Unmarshal(b, &out)
	if out.ChannelID != "forge" || out.Err != nil {
		t.Fatalf("got %+v", out)
	}
}

func TestStreamErrorMsgRoundTripWithPartialContent(t *testing.T) {
	in := StreamErrorMsg{
		ChannelID:      "ruling",
		Err:            errors.New("upstream failed"),
		PartialContent: "partial text before error",
	}
	b, err := msgpack.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out StreamErrorMsg
	if err := msgpack.Unmarshal(b, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out.ChannelID != in.ChannelID {
		t.Fatalf("channel: %q want %q", out.ChannelID, in.ChannelID)
	}
	if out.Err == nil || out.Err.Error() != in.Err.Error() {
		t.Fatalf("err: %v want %v", out.Err, in.Err)
	}
	if out.PartialContent != in.PartialContent {
		t.Fatalf("partial_content: %q want %q", out.PartialContent, in.PartialContent)
	}
}

// TestTerminalMsgLingAttributionRoundTrip locks the same rider onto the two
// terminal messages: an error or interrupt of one ling must be attributable
// after crossing the wire, and stay empty for channel-wide messages.
func TestTerminalMsgLingAttributionRoundTrip(t *testing.T) {
	inErr := StreamErrorMsg{ChannelID: "e994", Err: errors.New("boom"), PartialContent: "half", LingID: "ling-1"}
	b, err := msgpack.Marshal(inErr)
	if err != nil {
		t.Fatalf("marshal error msg: %v", err)
	}
	var outErr StreamErrorMsg
	if err := msgpack.Unmarshal(b, &outErr); err != nil {
		t.Fatalf("unmarshal error msg: %v", err)
	}
	if outErr.LingID != "ling-1" || outErr.ChannelID != "e994" || outErr.PartialContent != "half" {
		t.Fatalf("error msg round trip: %+v", outErr)
	}

	inInt := StreamInterruptedMsg{ChannelID: "e994", PartialContent: "half", LingID: "ling-2"}
	b, err = msgpack.Marshal(inInt)
	if err != nil {
		t.Fatalf("marshal interrupted msg: %v", err)
	}
	var outInt StreamInterruptedMsg
	if err := msgpack.Unmarshal(b, &outInt); err != nil {
		t.Fatalf("unmarshal interrupted msg: %v", err)
	}
	if outInt != inInt {
		t.Fatalf("interrupted msg round trip: got %+v want %+v", outInt, inInt)
	}

	// Channel-wide messages keep an empty token.
	var plainInt StreamInterruptedMsg
	b, _ = msgpack.Marshal(StreamInterruptedMsg{ChannelID: "e994"})
	if err := msgpack.Unmarshal(b, &plainInt); err != nil {
		t.Fatalf("unmarshal plain interrupted msg: %v", err)
	}
	if plainInt.LingID != "" {
		t.Fatalf("unattributed interrupt leaked attribution: %+v", plainInt)
	}
}

// TestRemainingTerminalMsgLingAttributionRoundTrip extends the rider contract to
// the truncation and overflow messages: both are per-ling terminal events, so
// their attribution must survive the wire and stay empty for channel-wide ones.
func TestRemainingTerminalMsgLingAttributionRoundTrip(t *testing.T) {
	inMax := StreamMaxTokensReachedMsg{ChannelID: "e994", Content: "cut", LingID: "ling-1"}
	b, err := msgpack.Marshal(inMax)
	if err != nil {
		t.Fatalf("marshal max tokens: %v", err)
	}
	var outMax StreamMaxTokensReachedMsg
	if err := msgpack.Unmarshal(b, &outMax); err != nil {
		t.Fatalf("unmarshal max tokens: %v", err)
	}
	if outMax != inMax {
		t.Fatalf("max tokens round trip: got %+v want %+v", outMax, inMax)
	}

	inOverflow := StreamContextOverflowMsg{ChannelID: "e994", Window: 4096, LingID: "ling-2"}
	b, err = msgpack.Marshal(inOverflow)
	if err != nil {
		t.Fatalf("marshal overflow: %v", err)
	}
	var outOverflow StreamContextOverflowMsg
	if err := msgpack.Unmarshal(b, &outOverflow); err != nil {
		t.Fatalf("unmarshal overflow: %v", err)
	}
	if outOverflow != inOverflow {
		t.Fatalf("overflow round trip: got %+v want %+v", outOverflow, inOverflow)
	}
}

// TestRitualStepMsgStatsRoundTrip locks the RitualStats payload onto the
// daemon-to-TUI wire: the completion breakdown (including time.Duration
// fields and step retries) must survive a msgpack round trip unchanged.
func TestRitualStepMsgStatsRoundTrip(t *testing.T) {
	in := RitualStepMsg{
		ChannelID:   "e14",
		RitualName:  "swift-strike",
		ExecutionID: "exec-1",
		StepIndex:   3,
		TotalSteps:  3,
		Status:      "ritual_completed",
		Message:     "4h27m51s",
		Stats: &RitualStats{
			ModelTime:    3 * time.Minute,
			OtherTime:    9*time.Minute + 27*time.Second,
			RulerWait:    3 * time.Hour,
			InputTokens:  412000,
			OutputTokens: 18000,
			StepRetries:  []StepRetries{{Step: "drafting", Count: 4}},
		},
	}
	b, err := msgpack.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out RitualStepMsg
	if err := msgpack.Unmarshal(b, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out.Stats == nil {
		t.Fatalf("stats round trip: stats is nil")
	}
	if out.Stats.ModelTime != in.Stats.ModelTime ||
		out.Stats.OtherTime != in.Stats.OtherTime ||
		out.Stats.RulerWait != in.Stats.RulerWait ||
		out.Stats.InputTokens != in.Stats.InputTokens ||
		out.Stats.OutputTokens != in.Stats.OutputTokens {
		t.Fatalf("stats round trip: got %+v want %+v", *out.Stats, *in.Stats)
	}
	if len(out.Stats.StepRetries) != 1 || out.Stats.StepRetries[0] != (StepRetries{Step: "drafting", Count: 4}) {
		t.Fatalf("step retries round trip: got %+v", out.Stats.StepRetries)
	}
}
