package tui

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/treeol/wakil/internal/proxy"
)

// readClipboardImageBytes reads image data from the system clipboard. It
// selects the appropriate backend by environment rather than trying all
// three serially (3s timeout each = 9s worst case on a hung backend).
// WAYLAND_DISPLAY → wl-paste, DISPLAY → xclip, darwin → pbpaste.
// Falls back to serial probing if no display variable is set.
//
// A 3s timeout bounds each backend — xclip -o can block indefinitely when the
// selection owner is unresponsive. The timeout ensures readClipboardCmd always
// returns a clipboardImageMsg, preventing pasteReadInFlight from wedging the
// keyboard indefinitely.
func readClipboardImageBytes() ([]byte, error) {
	// Build ordered, deduplicated candidate list: environment-preferred
	// backends first, then any remaining backends not already tried.
	var candidates []clipboardBackend
	seen := make(map[string]bool)
	add := func(b clipboardBackend) {
		if seen[b.cmd] {
			return
		}
		seen[b.cmd] = true
		candidates = append(candidates, b)
	}
	if os.Getenv("WAYLAND_DISPLAY") != "" {
		add(clipboardBackend{"wl-paste", []string{"-t", "image/png"}})
	}
	if os.Getenv("DISPLAY") != "" {
		add(clipboardBackend{"xclip", []string{"-selection", "clipboard", "-t", "image/png", "-o"}})
	}
	if runtime.GOOS == "darwin" {
		add(clipboardBackend{"pbpaste", []string{"-Prefer", "png"}})
	}
	for _, b := range clipboardBackends {
		add(b)
	}

	var timeoutErr error
	sawInstalled := false
	for _, b := range candidates {
		data, err := runClipboardBackend(b)
		if err == nil && len(data) > 0 {
			return data, nil
		}
		if err != nil && errors.Is(err, exec.ErrNotFound) {
			continue
		}
		// Backend binary is installed (including empty output with nil err).
		sawInstalled = true
		if err != nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || isClipboardTimeoutErr(err)) {
			if timeoutErr == nil {
				timeoutErr = err
			}
			continue
		}
		// Empty output or non-zero exit: clipboard has no image / is empty.
		continue
	}
	if timeoutErr != nil {
		return nil, timeoutErr
	}
	if sawInstalled {
		return nil, errClipboardNoImage
	}
	return nil, errNoClipboardBackend
}

// runClipboardBackend runs a single clipboard backend. It is a variable
// so tests can stub backend execution.
var runClipboardBackend = func(b clipboardBackend) ([]byte, error) { return b.run() }

func isClipboardTimeoutErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "timed out") || strings.Contains(msg, "timeout") || strings.Contains(msg, "canceled") || strings.Contains(msg, "cancelled")
}

// clipboardBackend is one clipboard provider command + its arguments.
type clipboardBackend struct {
	cmd  string
	args []string
}

// clipboardBackends is the fallback list used when no display environment
// variable is set. Ordered by likelihood: Wayland, X11, macOS.
var clipboardBackends = []clipboardBackend{
	{"wl-paste", []string{"-t", "image/png"}},
	{"xclip", []string{"-selection", "clipboard", "-t", "image/png", "-o"}},
	{"pbpaste", []string{"-Prefer", "png"}},
}

// clipboardReadTimeout bounds each backend command. If the clipboard owner
// is unresponsive, the command is killed after this duration and the next
// backend is tried (or errNoClipboardBackend is returned).
const clipboardReadTimeout = 3 * time.Second

// clipboardReadWaitDelay bounds the wait for the process's stdout/stderr
// pipes to close after the context deadline kills the process. This handles
// backends that fork children holding inherited pipes.
const clipboardReadWaitDelay = 1 * time.Second

func (b clipboardBackend) run() ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), clipboardReadTimeout)
	defer cancel()
	c := exec.CommandContext(ctx, b.cmd, b.args...)
	c.WaitDelay = clipboardReadWaitDelay
	data, err := c.Output()
	if ctx.Err() == context.DeadlineExceeded {
		return nil, &clipboardError{msg: b.cmd + " timed out after " + clipboardReadTimeout.String(), cause: context.DeadlineExceeded}
	}
	if ctx.Err() == context.Canceled {
		return nil, &clipboardError{msg: b.cmd + " canceled", cause: context.Canceled}
	}
	return data, err
}

// errNoClipboardBackend is returned when none of the clipboard backends
// (wl-paste, xclip, pbpaste) are available or produced output.
var errNoClipboardBackend = &clipboardError{msg: "no clipboard backend available (install wl-paste, xclip, or run on macOS)"}

var errClipboardNoImage = &clipboardError{msg: "clipboard is empty or does not contain an image"}

type clipboardError struct {
	msg   string
	cause error
}

func (e *clipboardError) Error() string { return e.msg }

func (e *clipboardError) Unwrap() error { return e.cause }

// readClipboardCmd constructs a tea.Cmd that reads the host clipboard and
// returns a clipboardImageMsg. Runs off the event loop so the exec doesn't
// block keystroke processing.
func readClipboardCmd() tea.Cmd {
	return func() tea.Msg {
		data, err := readClipboardImageBytes()
		if err != nil {
			return clipboardImageMsg{Err: err.Error()}
		}
		// Validate the clipboard data is actually an image before loading.
		mime, ok := proxy.DetectMIME(data)
		if !ok {
			return clipboardImageMsg{Err: "clipboard does not contain a recognizable image (png, jpeg, gif, webp)"}
		}
		// Defensive against a contract break in proxy: this is a
		// cross-package value, and a malformed one would panic here inside a
		// tea.Cmd goroutine rather than surface an error to the user.
		_, subtype, found := strings.Cut(mime, "/")
		if !found || subtype == "" {
			return clipboardImageMsg{Err: "clipboard image type not recognised (got " + mime + ")"}
		}
		img, loadErr := proxy.LoadImageFromBytes(data, "clipboard:"+subtype)
		if loadErr != nil {
			return clipboardImageMsg{Err: loadErr.Error()}
		}
		return clipboardImageMsg{Img: img}
	}
}

// looksLikeBinaryPaste reports whether pasted runes look like the mangled
// remains of a binary image paste. This is used to detect binary pastes
// (e.g. a screenshot pasted into the terminal) so they can be routed through
// the image pipeline instead of corrupting the text input.
//
// Detection cannot rely on intact magic bytes: bubbletea's bracketed-paste
// decoder drops invalid-UTF-8 bytes (PNG's leading 0x89, JPEG's 0xFF 0xD8 —
// see detectBracketedPaste in bubbletea/key_sequences.go, which discards
// utf8.RuneError), and most terminals strip NUL/control bytes from pastes as
// paste-injection protection. What reliably survives is the printable-ASCII
// scaffolding of the format: "PNG" + "IHDR" for PNG, "JFIF"/"Exif" for JPEG,
// "GIF87a"/"GIF89a" for GIF, "RIFF"+"WEBP" for WebP.
//
// Checks, in order:
//  1. NUL anywhere → binary (kept for terminals that do pass NULs through).
//  2. Intact magic bytes at the start (terminals that pass everything).
//  3. Mangled signature remnants near the start:
//     - "PNG" within the first 2 runes AND "IHDR" within the first 64
//     (a PNG's IHDR chunk always sits within ~30 bytes of the header)
//     - "JFIF" or "Exif" within the first 16 runes
//     - "GIF87a" or "GIF89a" at position 0
//     - "RIFF" at position 0 AND "WEBP" within the first 16 runes
//
// A normal text paste never matches: it has no NULs, no image magic, and
// does not open with these format markers in these exact positions.
func looksLikeBinaryPaste(runes []rune) bool {
	if len(runes) == 0 {
		return false
	}

	// 1. NUL — the universal binary marker, when the terminal passes it.
	for _, r := range runes {
		if r == 0 {
			return true
		}
	}

	// 2. Intact magic bytes (nothing was stripped). Collect a Latin-1 byte
	// prefix for sniffing; stop at the first rune that can't be a raw byte.
	bs := make([]byte, 0, 16)
	for _, r := range runes {
		if r > 0xFF {
			break
		}
		bs = append(bs, byte(r))
		if len(bs) >= 16 {
			break
		}
	}
	if _, ok := proxy.DetectMIME(bs); ok {
		return true
	}

	// 3. Mangled signature remnants. Work on a bounded prefix — signatures
	// live at the start of the file, so scanning further only adds noise.
	head := runes
	if len(head) > 64 {
		head = head[:64]
	}
	s := string(head)

	// PNG: 0x89 dropped → "PNG" lands at position 0 or 1; IHDR follows
	// within the first chunk (~30 bytes in, well inside 64 runes).
	if idx := strings.Index(s, "PNG"); idx >= 0 && idx <= 1 && strings.Contains(s, "IHDR") {
		return true
	}
	// JPEG: 0xFF 0xD8 0xFF 0xE0 dropped → "JFIF"/"Exif" appears near the start.
	first16 := s
	if len(first16) > 16 {
		first16 = first16[:16]
	}
	if strings.Contains(first16, "JFIF") || strings.Contains(first16, "Exif") {
		return true
	}
	// GIF: magic is fully printable ASCII and survives intact at position 0.
	if strings.HasPrefix(s, "GIF87a") || strings.HasPrefix(s, "GIF89a") {
		return true
	}
	// WebP: "RIFF" survives at position 0; the 4 binary size bytes between
	// RIFF and WEBP may be dropped/kept, so allow WEBP anywhere in the
	// first 16 runes.
	if strings.HasPrefix(s, "RIFF") && strings.Contains(first16, "WEBP") {
		return true
	}
	return false
}

// containsBinary is the legacy name for looksLikeBinaryPaste, kept so the
// call site in tui.go and existing tests read naturally.
//
// Known false positive, accepted on purpose: prose that begins with "PNG"
// (at rune 0 or 1) and mentions "IHDR" within the first 64 runes is classified
// as binary. Such input is pathological for a chat prompt, and the failure mode
// is a dropped clipboard paste, not data loss.
func containsBinary(runes []rune) bool {
	return looksLikeBinaryPaste(runes)
}

// binaryPasteStart scans s for the start of mangled binary-image content and
// returns its rune index, or -1 when none is found. Unlike looksLikeBinaryPaste
// (which is position-anchored for whole-paste checks), this searches anywhere
// in the string — it runs against the accumulated TEXTAREA content, where the
// user may have typed real text before pasting ("describe this: <garbage>").
// The prefix before the returned index is the user's text and is preserved.
//
// Because this scans content that may include hand-typed prose, a signature
// hit alone is not enough — it must be CONFIRMED by one of:
//   - a NUL rune anywhere (never valid text),
//   - PNG chunk train: "IHDR" plus a second chunk marker (IDAT/IEND/tEXt/…)
//     after the signature — prose mentions IHDR, real remnants carry the
//     chunk sequence,
//   - a garbage tail: ≥ binaryTailMinRunes runes after the signature with a
//     symbol ratio ≥ binaryTailSymbolRatio — mangled compressed image data
//     is symbol-dense; prose and even code are not, at that length.
//
// False positives are still possible (pasting a hexdump analysis that lists
// PNG chunk names). The caller keeps the cut text in a stash and restores it
// if the clipboard read yields no image — a false positive costs a visible
// note, never data.
func binaryPasteStart(s string) int {
	runes := []rune(s)

	// NUL anywhere confirms binary unconditionally; the cut starts at the
	// earlier of the NUL and any signature.
	nulIdx := -1
	for i, r := range runes {
		if r == 0 {
			nulIdx = i
			break
		}
	}

	sig := signatureStart(s)
	if sig < 0 {
		if nulIdx >= 0 {
			return nulIdx
		}
		// No signature and no NUL: the paste may still be binary if the
		// terminal stripped all non-UTF-8 bytes (bubbletea drops RuneError,
		// so only ASCII survives) and the image format lacks a recognized
		// ASCII scaffold (e.g. JPEG without JFIF/Exif, BMP, TIFF). Use a
		// signature-independent garbage heuristic: the surviving printable
		// chars from compressed image data are symbol-dense and space-
		// starved. Require BOTH discriminators (higher confidence without
		// a signature) and a longer threshold (256 vs 96). The stash-and-
		// restore fallback bounds the cost of a false positive.
		if len(runes) >= binaryTailMinRunesNoSig {
			if symbolRatio(runes) >= binaryTailSymbolRatioNoSig && spaceRatio(runes) <= binaryTailMaxSpaceRatioNoSig {
				return 0
			}
		}
		return -1
	}
	if nulIdx >= 0 {
		if nulIdx < sig {
			return nulIdx
		}
		return sig
	}

	tail := string(runes[sig:])
	// PNG chunk train: IHDR plus at least one more chunk type marker.
	if strings.Contains(tail, "IHDR") {
		for _, chunk := range []string{"IDAT", "IEND", "tEXt", "PLTE", "pHYs", "sRGB", "gAMA", "bKGD", "tIME"} {
			if strings.Contains(tail, chunk) {
				return sig
			}
		}
	}
	// Garbage tail: long enough to sample AND statistically non-prose.
	// Two independent discriminators, either confirms:
	//   - symbol density: mangled compressed data is ~12-13% non-prose
	//     symbols (uniform printable ASCII); prose is ~2-5%. Threshold
	//     sits between them.
	//   - space scarcity: prose/code has a space every ~5-8 runes (≥10%);
	//     binary garbage has space at the uniform rate (~1%). This is the
	//     stronger signal and catches garbage whose symbols happen to
	//     cluster inside the prose-punctuation allowlist.
	tailRunes := runes[sig:]
	if len(tailRunes) >= binaryTailMinRunes {
		if symbolRatio(tailRunes) >= binaryTailSymbolRatio || spaceRatio(tailRunes) <= binaryTailMaxSpaceRatio {
			return sig
		}
	}
	return -1
}

// binaryTailMinRunesNoSig is the minimum content length for the signature-
// independent garbage heuristic. Same as the with-signature threshold (96)
// because compressed image data produces a clear symbol/space signal even
// at that length — and requiring more would miss smaller images whose
// signatures were stripped by terminal sanitization.
const binaryTailMinRunesNoSig = 96

// binaryTailSymbolRatioNoSig is the symbol-ratio threshold for the no-signature
// path. Uniform printable ASCII (what survives when the terminal strips
// non-UTF-8 bytes) has symbolRatio ≈ 0.116; prose is 2-5%. 0.10 sits below
// the uniform-ASCII floor and above prose, so binary garbage matches but
// typed text never does.
const binaryTailSymbolRatioNoSig = 0.10

// binaryTailMaxSpaceRatioNoSig is the space-ratio ceiling for the no-signature
// path. Same as the with-signature threshold — space scarcity is the stronger
// signal and doesn't need tightening.
const binaryTailMaxSpaceRatioNoSig = 0.02

// binaryTailMinRunes is the minimum content length after a signature hit for
// the garbage-tail confirmation to apply. Real image pastes are KBs even
// after mangling; a sentence mentioning "JFIF" is not.
const binaryTailMinRunes = 96

// binaryTailSymbolRatio is the minimum fraction of non-prose runes in the
// tail sample. Mangled compressed data lands ~12-13% symbols among surviving
// printable ASCII; English prose is ~2-5%. 0.09 sits between prose and
// garbage while staying below the garbage floor.
const binaryTailSymbolRatio = 0.09

// binaryTailMaxSpaceRatio is the maximum fraction of space runes for a tail
// to count as binary garbage. Prose and code carry ≥10% spaces; uniform
// printable garbage carries ~1%.
const binaryTailMaxSpaceRatio = 0.04

// spaceRatio returns the fraction of space runes in a sample of up to 256.
func spaceRatio(runes []rune) float64 {
	sample := runes
	if len(sample) > 256 {
		sample = sample[:256]
	}
	if len(sample) == 0 {
		return 0
	}
	spaces := 0
	for _, r := range sample {
		if r == ' ' {
			spaces++
		}
	}
	return float64(spaces) / float64(len(sample))
}

// symbolRatio returns the fraction of runes (sampled up to 256) that are not
// typical of prose or code: not letters, digits, whitespace, or common
// punctuation.
func symbolRatio(runes []rune) float64 {
	sample := runes
	if len(sample) > 256 {
		sample = sample[:256]
	}
	if len(sample) == 0 {
		return 0
	}
	symbols := 0
	for _, r := range sample {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == ' ', r == '\n', r == '\r', r == '\t':
		case strings.ContainsRune(`.,:;!?'"()-_/=<>{}[]`, r):
		default:
			symbols++
		}
	}
	return float64(symbols) / float64(len(sample))
}

// signatureStart returns the rune index of the earliest image-signature
// remnant in s, or -1. Position-independent companion to the anchored checks
// in looksLikeBinaryPaste.
func signatureStart(s string) int {
	best := -1
	upd := func(byteIdx int) {
		if byteIdx < 0 {
			return
		}
		ri := len([]rune(s[:byteIdx]))
		if best == -1 || ri < best {
			best = ri
		}
	}
	// PNG: "IHDR" within ~64 runes after "PNG" (byte window is a safe
	// overestimate of the rune window).
	if i := strings.Index(s, "PNG"); i >= 0 {
		window := s[i:]
		if len(window) > 64*4 {
			window = window[:64*4]
		}
		if strings.Contains(window, "IHDR") {
			upd(i)
		}
	}
	upd(strings.Index(s, "JFIF"))
	upd(strings.Index(s, "Exif"))
	upd(strings.Index(s, "GIF87a"))
	upd(strings.Index(s, "GIF89a"))
	// WebP: "WEBP" within ~16 runes after "RIFF".
	if i := strings.Index(s, "RIFF"); i >= 0 {
		window := s[i:]
		if len(window) > 16*4 {
			window = window[:16*4]
		}
		if strings.Contains(window, "WEBP") {
			upd(i)
		}
	}
	return best
}

// reconcileImageChips reconciles the image chips inserted into the text input
// with the pending images at send time. For each tracked chip:
//   - chip still present in the input → strip it from the outgoing text
//     (the image itself travels via PendingImages, not as text);
//   - chip deleted by the user → detach the matching pending image
//     (deleting the chip is how you un-attach an image before sending).
//
// Only chip-tracked images are ever detached — images queued via
// /image <path> or --attach-image have no chip and pass through untouched.
// Returns the cleaned input text and the surviving pending images.
func reconcileImageChips(input string, chips []string, pending []proxy.ImagePart) (string, []proxy.ImagePart) {
	for _, chip := range chips {
		if idx := strings.Index(input, chip); idx >= 0 {
			// Chip present: remove it (and one trailing space, which the
			// insertion added) from the outgoing text.
			end := idx + len(chip)
			if end < len(input) && input[end] == ' ' {
				end++
			}
			input = input[:idx] + input[end:]
			continue
		}
		// Chip deleted: detach the first pending image with this placeholder.
		for i, img := range pending {
			if img.Placeholder() == chip {
				pending = append(pending[:i:i], pending[i+1:]...)
				break
			}
		}
	}
	return strings.TrimSpace(input), pending
}

// pastePlaceholderPrefix is the prefix of collapsed-paste placeholders.
const pastePlaceholderPrefix = "[Pasted text +"

// countLines counts the number of lines in s, counting a trailing newline as
// starting a new (empty) line — matching how editors count lines.
func countLines(s string) int {
	if s == "" {
		return 0
	}
	n := strings.Count(s, "\n")
	// If the string doesn't end with a newline, the last partial line still
	// counts as a line. If it does end with a newline, the trailing empty line
	// is not counted (consistent with wc -l when the input ends in \n).
	if !strings.HasSuffix(s, "\n") {
		n++
	}
	return n
}

// makePastePlaceholder returns a "[Pasted text +N lines]" string for the given
// pasted content. A short content hash suffix disambiguates pastes with the
// same line count so multiple collapsed pastes in one input don't collide.
func makePastePlaceholder(text string) string {
	lines := countLines(text)
	h := fnvHash(text)
	return sprint("%s%d lines %s]", pastePlaceholderPrefix, lines, h)
}

// fnvHash returns a short 6-char FNV-1a hash of s, used to disambiguate paste
// placeholders with the same line count.
func fnvHash(s string) string {
	const (
		offsetBasis = 14695981039346656037
		prime       = 1099511628211
	)
	h := uint64(offsetBasis)
	for i := 0; i < len(s); i++ {
		h *= prime
		h ^= uint64(s[i])
	}
	// Base36 keeps it compact and alphanumeric.
	return strconv.FormatUint(h, 36)[:6]
}

// runeCountOfKey returns how many runes a key event contributes to the
// textarea content: the rune payload for KeyRunes, 1 for space/enter.
func runeCountOfKey(msg tea.KeyMsg) int {
	if msg.Type == tea.KeyRunes {
		return len(msg.Runes)
	}
	return 1
}

// shouldCollapsePaste returns true if the pasted text is large enough to
// warrant collapsing into a placeholder.
func shouldCollapsePaste(text string) bool {
	return countLines(text) >= pasteCollapseMinLines
}

// collapseLiveBurst folds the current burst's textarea tail (from
// pasteBurstStart on) into the paste stash and shows a placeholder instead.
// On the first call for a burst the accumulated text is replaced by a fresh
// placeholder; on later calls (more fragments of the same burst) the old
// placeholder's stashed text is merged with the new tail and the placeholder
// is regenerated with the updated line count.
func (m tuiModel) collapseLiveBurst() tuiModel {
	all := []rune(m.ta.Value())
	if m.pasteBurstStart < 0 || m.pasteBurstStart > len(all) {
		return m
	}
	tail := string(all[m.pasteBurstStart:])
	if m.pasteBurstPh != "" {
		// Continuing an already-collapsed burst: the textarea holds
		// prefix + oldPlaceholder + " " + newFragment. Strip the old
		// placeholder (and its trailing space) from the tail before
		// merging with the stashed text — otherwise the literal
		// placeholder string bakes into the stash and leaks into the
		// submitted prompt at send time.
		tail = strings.TrimPrefix(tail, m.pasteBurstPh+" ")
		prev := m.pasteStash[m.pasteBurstPh]
		delete(m.pasteStash, m.pasteBurstPh)
		tail = prev + tail
	}
	if !shouldCollapsePaste(tail) {
		// Below the line threshold — but if we already collapsed once, keep
		// the collapse (the user saw a placeholder; flashing the full text
		// back would be worse). Only pre-collapse calls may bail.
		if m.pasteBurstPh == "" {
			return m
		}
	}
	if m.pasteStash == nil {
		m.pasteStash = make(map[string]string)
	}
	ph := makePastePlaceholder(tail)
	m.pasteStash[ph] = tail
	m.pasteBurstPh = ph
	m.ta.SetValue(string(all[:m.pasteBurstStart]) + ph + " ")
	m.ta.CursorEnd()
	return m
}

// expandPastedText replaces every placeholder in pasteStash with its original
// full text. Placeholders that the user deleted from the textarea are not
// expanded (they're absent from the input). After expansion, the stash is
// cleared by the caller — each paste is expanded exactly once at send time.
func expandPastedText(input string, stash map[string]string) string {
	if len(stash) == 0 {
		return input
	}
	for placeholder, original := range stash {
		input = strings.ReplaceAll(input, placeholder, original)
	}
	return input
}

// prunePasteStash removes stash entries whose placeholder is absent from the
// current textarea value. This reclaims entries orphaned by the user deleting
// a placeholder before sending. The live burst placeholder (if any) is still
// in the textarea, so it is never pruned. Call this after ta.Update to catch
// deletions, backspaces, and any other edit that removes a placeholder.
func (m tuiModel) prunePasteStash() tuiModel {
	if len(m.pasteStash) == 0 {
		return m
	}
	val := m.ta.Value()
	for ph := range m.pasteStash {
		if ph != m.pasteBurstPh && !strings.Contains(val, ph) {
			delete(m.pasteStash, ph)
		}
	}
	return m
}
