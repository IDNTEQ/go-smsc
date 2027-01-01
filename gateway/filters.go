package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/idnteq/go-smsc/smpp"
)

// Filters refuse a submit before it is accepted: a blocked destination
// number, a sender ID rule or a keyword rule. They are kept in the store,
// managed through the admin API (and the config import) and apply at once to
// SMPP and REST submits.
//
//   - Blocked numbers: exact destination numbers; a leading "+" is ignored.
//   - Sender ID rules: a sender ID (any case), or a prefix ending in "*".
//   - Keyword rules: a word or phrase in the text (any case), as a whole word
//     or anywhere. Binary messages and texts that cannot be decoded pass. Each
//     part of a message the client split is checked on its own.
//
// A rule can name accounts it does not apply to (Except): for example the
// bank's own account may send as "BANK".

// Store keys of the filters.
const (
	filterNumberPrefix  = "filter:number:"
	filterSenderPrefix  = "filter:sender:"
	filterKeywordPrefix = "filter:keyword:"
)

// Kinds of filter, as in FilterHit.Filter and the metric label.
const (
	FilterNumber  = "number"
	FilterSender  = "sender"
	FilterKeyword = "keyword"
)

// Match modes of a keyword rule.
const (
	MatchWord     = "word"
	MatchContains = "contains"
)

// BlockedNumber is a destination number that no submit may reach.
type BlockedNumber struct {
	Number  string    `json:"number"`
	Note    string    `json:"note,omitempty"`
	AddedBy string    `json:"added_by,omitempty"`
	AddedAt time.Time `json:"added_at"`
}

// FilterRule is a sender ID rule or a keyword rule.
type FilterRule struct {
	// Pattern: a sender ID or a prefix ending in "*" (sender rules); a word or
	// phrase (keyword rules). Its lower case form is the rule's id.
	Pattern string `json:"pattern"`
	// Match (keyword rules): "word" (default) or "contains".
	Match string `json:"match,omitempty"`
	// Except lists the accounts the rule does not apply to.
	Except []string `json:"except,omitempty"`
	Note   string   `json:"note,omitempty"`
}

// ID is the rule's key: its pattern in lower case.
func (r *FilterRule) ID() string { return ruleID(r.Pattern) }

func ruleID(pattern string) string { return strings.ToLower(strings.TrimSpace(pattern)) }

// FilterHit says which filter refused a submit.
type FilterHit struct {
	Filter string `json:"filter"`         // number, sender or keyword
	Rule   string `json:"rule,omitempty"` // the number or the rule's pattern
}

// Reason is the hit in words, for the message log and the CDR.
func (h *FilterHit) Reason() string {
	switch h.Filter {
	case FilterNumber:
		return "number blocked"
	case FilterSender:
		return "sender ID blocked (" + h.Rule + ")"
	default:
		return "keyword blocked (" + h.Rule + ")"
	}
}

// SMPPStatus is the command_status a client gets for the hit.
func (h *FilterHit) SMPPStatus() uint32 {
	switch h.Filter {
	case FilterNumber:
		return smpp.StatusInvDstAdr
	case FilterSender:
		return smpp.StatusInvSrcAdr
	default:
		return smpp.StatusSubmitFail
	}
}

// Filters holds the filters in memory, backed by the store.
type Filters struct {
	store   *MessageStore
	numbers *ShardMap[struct{}]

	mu       sync.RWMutex
	senders  map[string]*FilterRule // by ID
	keywords map[string]*FilterRule
}

// NewFilters loads the filters kept in store; a nil store gives empty
// filters that cannot be changed.
func NewFilters(store *MessageStore) (*Filters, error) {
	f := &Filters{store: store, numbers: NewShardMap[struct{}](), senders: map[string]*FilterRule{}, keywords: map[string]*FilterRule{}}
	if store == nil {
		return f, nil
	}
	store.onSettings(f.read)
	return f, f.read()
}

// read brings the filters to what is stored.
func (f *Filters) read() error {
	stored := map[string]struct{}{}
	err := f.store.ScanPrefix(filterNumberPrefix, func(key string, _ []byte) error {
		stored[strings.TrimPrefix(key, filterNumberPrefix)] = struct{}{}
		return nil
	})
	if err != nil {
		return err
	}
	senders, keywords := map[string]*FilterRule{}, map[string]*FilterRule{}
	for prefix, m := range map[string]map[string]*FilterRule{filterSenderPrefix: senders, filterKeywordPrefix: keywords} {
		err := f.store.ScanPrefix(prefix, func(key string, data []byte) error {
			var r FilterRule
			if err := json.Unmarshal(data, &r); err != nil {
				return fmt.Errorf("%s: %w", key, err)
			}
			m[r.ID()] = &r
			return nil
		})
		if err != nil {
			return err
		}
	}
	var gone []string
	f.numbers.Range(func(n string, _ struct{}) bool {
		if _, ok := stored[n]; !ok {
			gone = append(gone, n)
		}
		return true
	})
	for _, n := range gone {
		f.numbers.Delete(n)
	}
	for n := range stored {
		f.numbers.Set(n, struct{}{})
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.senders, f.keywords = senders, keywords
	return nil
}

// ---- checking ----

// Check returns the filter that refuses a submit from account, or nil. text
// is called only when there are keyword rules; ok false means the message has
// no text to check (binary, or a coding that does not decode).
func (f *Filters) Check(account, source, dest string, text func() (string, bool)) *FilterHit {
	if f == nil {
		return nil
	}
	if n := NormalizeNumber(dest); n != "" {
		if _, ok := f.numbers.Get(n); ok {
			return &FilterHit{Filter: FilterNumber, Rule: n}
		}
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	if len(f.senders) > 0 && source != "" {
		src := strings.ToLower(strings.TrimPrefix(source, "+"))
		for _, r := range f.senders {
			if r.applies(account) && senderMatches(r.ID(), src) {
				return &FilterHit{Filter: FilterSender, Rule: r.Pattern}
			}
		}
	}
	if len(f.keywords) > 0 && text != nil {
		var norm string
		decoded := false
		for _, r := range f.keywords {
			if !r.applies(account) {
				continue
			}
			if !decoded {
				t, ok := text()
				if !ok {
					return nil
				}
				norm, decoded = normalizeText(t), true
			}
			if keywordMatches(norm, normalizeText(r.Pattern), r.Match) {
				return &FilterHit{Filter: FilterKeyword, Rule: r.Pattern}
			}
		}
	}
	return nil
}

func (r *FilterRule) applies(account string) bool { return !slices.Contains(r.Except, account) }

// senderMatches: id is a rule's id (lower case), src the sender in lower case
// without a leading "+".
func senderMatches(id, src string) bool {
	id = strings.TrimPrefix(id, "+")
	if p, ok := strings.CutSuffix(id, "*"); ok {
		return strings.HasPrefix(src, p)
	}
	return src == id
}

// normalizeText is lower case with every run of white space as one space.
func normalizeText(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(s)), " ")
}

func keywordMatches(text, kw, match string) bool {
	if kw == "" {
		return false
	}
	if match == MatchContains {
		return strings.Contains(text, kw)
	}
	for i := 0; ; {
		j := strings.Index(text[i:], kw)
		if j < 0 {
			return false
		}
		start, end := i+j, i+j+len(kw)
		if wordEdge(text, start, true) && wordEdge(text, end, false) {
			return true
		}
		i = start + 1
	}
}

// wordEdge reports whether position i of s is a word boundary: the rune
// before (start) or at (end) i is not a letter or digit.
func wordEdge(s string, i int, start bool) bool {
	if start {
		if i == 0 {
			return true
		}
		r, _ := utf8.DecodeLastRuneInString(s[:i])
		return !isWordRune(r)
	}
	if i >= len(s) {
		return true
	}
	r, _ := utf8.DecodeRuneInString(s[i:])
	return !isWordRune(r)
}

func isWordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

// SubmitText returns the text of a submit_sm body for the keyword filter: its
// short_message (or message_payload) without a user data header, decoded by
// data_coding. ok is false for binary data and codings it does not read.
func SubmitText(body []byte) (string, bool) {
	s, err := parseSubmitSM(body)
	if err != nil {
		return "", false
	}
	ud := s.UserData
	if s.UDHI() && len(ud) > 0 {
		n := int(ud[0]) + 1
		if n > len(ud) {
			return "", false
		}
		ud = ud[n:]
	}
	dcs := s.DataCoding
	switch {
	case dcs == 0x00:
		return smpp.DecodeGSM7Unpacked(ud), true
	case dcs == 0x01:
		t, err := smpp.DecodeIA5(ud)
		return t, err == nil
	case dcs == 0x03:
		t, err := smpp.DecodeLatin1(ud)
		return t, err == nil
	case dcs == 0x08:
		t, err := smpp.DecodeUCS2(ud)
		return t, err == nil
	case dcs >= 0x10 && dcs <= 0x3F && dcs&0x20 == 0: // general data coding with a class, uncompressed
		switch (dcs >> 2) & 0x03 {
		case 0:
			return smpp.DecodeGSM7Unpacked(ud), true
		case 2:
			t, err := smpp.DecodeUCS2(ud)
			return t, err == nil
		}
	case dcs >= 0xF0 && dcs&0x04 == 0: // message class, GSM 7-bit
		return smpp.DecodeGSM7Unpacked(ud), true
	}
	return "", false
}

// ---- blocked numbers ----

// NormalizeNumber is a number as the filter keeps it: without white space,
// dashes and a leading "+". "" when what is left is not digits.
func NormalizeNumber(s string) string {
	s = strings.TrimPrefix(strings.Map(func(r rune) rune {
		if r == ' ' || r == '-' || r == '\t' {
			return -1
		}
		return r
	}, s), "+")
	if s == "" || len(s) > 20 {
		return ""
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return ""
		}
	}
	return s
}

// NumberCount is how many numbers are blocked.
func (f *Filters) NumberCount() int { return f.numbers.Len() }

// Blocked reports whether a number is blocked.
func (f *Filters) Blocked(number string) bool {
	_, ok := f.numbers.Get(NormalizeNumber(number))
	return ok
}

// AddNumbers blocks numbers (normalized; duplicates and numbers blocked
// already are skipped) and returns those it added.
func (f *Filters) AddNumbers(numbers []string, note, by string) ([]string, error) {
	if f.store == nil {
		return nil, errors.New("no store")
	}
	var added []string
	seen := map[string]bool{}
	now := time.Now().UTC()
	set := map[string]any{}
	for _, raw := range numbers {
		n := NormalizeNumber(raw)
		if n == "" {
			return nil, fmt.Errorf("%q is not a number (digits, an optional leading +)", strings.TrimSpace(raw))
		}
		if seen[n] || f.Blocked(n) {
			continue
		}
		seen[n] = true
		set[filterNumberPrefix+n] = &BlockedNumber{Number: n, Note: note, AddedBy: by, AddedAt: now}
		added = append(added, n)
	}
	if len(added) == 0 {
		return nil, nil
	}
	if err := f.store.SetAll(set, nil); err != nil {
		return nil, err
	}
	for _, n := range added {
		f.numbers.Set(n, struct{}{})
	}
	return added, nil
}

// RemoveNumbers unblocks numbers and returns those that were blocked.
func (f *Filters) RemoveNumbers(numbers []string) ([]string, error) {
	if f.store == nil {
		return nil, errors.New("no store")
	}
	var removed, keys []string
	for _, raw := range numbers {
		n := NormalizeNumber(raw)
		if n == "" || !f.Blocked(n) || slices.Contains(removed, n) {
			continue
		}
		removed, keys = append(removed, n), append(keys, filterNumberPrefix+n)
	}
	if len(removed) == 0 {
		return nil, nil
	}
	if err := f.store.SetAll(nil, keys); err != nil {
		return nil, err
	}
	for _, n := range removed {
		f.numbers.Delete(n)
	}
	return removed, nil
}

// NumberQuery selects blocked numbers.
type NumberQuery struct {
	Contains string // digits the number contains
	After    string // numbers after this one (the next page)
	Limit    int    // at most 500; default 100
}

// ListNumbers returns blocked numbers in order and the number to continue
// after ("" at the end).
func (f *Filters) ListNumbers(q NumberQuery) ([]BlockedNumber, string, error) {
	out := []BlockedNumber{}
	if f.store == nil {
		return out, "", nil
	}
	if q.Limit <= 0 || q.Limit > 500 {
		q.Limit = 100
	}
	contains := NormalizeNumber(q.Contains)
	after, next := "", ""
	if q.After != "" {
		after = filterNumberPrefix + q.After
	}
	const page = 1000
	for read := page; read == page && next == ""; {
		read = 0
		err := f.store.scanFrom(filterNumberPrefix, after, page, func(key string, data []byte) error {
			read++
			after = key
			n := strings.TrimPrefix(key, filterNumberPrefix)
			if next != "" || contains != "" && !strings.Contains(n, contains) {
				return nil
			}
			if len(out) == q.Limit {
				next = out[len(out)-1].Number
				return nil
			}
			var e BlockedNumber
			if json.Unmarshal(data, &e) != nil {
				e = BlockedNumber{Number: n}
			}
			out = append(out, e)
			return nil
		})
		if err != nil {
			return nil, "", err
		}
	}
	return out, next, nil
}

// AllNumbers returns every blocked number, in order.
func (f *Filters) AllNumbers() ([]BlockedNumber, error) {
	var all []BlockedNumber
	after := ""
	for {
		page, next, err := f.ListNumbers(NumberQuery{After: after, Limit: 500})
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if next == "" {
			return all, nil
		}
		after = next
	}
}

// ---- rules ----

// ruleSet returns the rules and the store prefix of a kind ("senders" or
// "keywords"); hold f.mu.
func (f *Filters) ruleSet(kind string) (map[string]*FilterRule, string, error) {
	switch kind {
	case "senders":
		return f.senders, filterSenderPrefix, nil
	case "keywords":
		return f.keywords, filterKeywordPrefix, nil
	}
	return nil, "", fmt.Errorf("no filter %q", kind)
}

// validRule checks and tidies a rule of a kind.
func validRule(kind string, r *FilterRule) error {
	r.Pattern = strings.TrimSpace(r.Pattern)
	r.Note = strings.TrimSpace(r.Note)
	r.Except = tidyList(r.Except)
	switch kind {
	case "senders":
		r.Match = ""
		p := strings.TrimSuffix(strings.TrimPrefix(r.Pattern, "+"), "*")
		if p == "" || len(p) > 20 || strings.ContainsAny(p, "*:/") {
			return errors.New("a sender ID rule needs a sender ID of up to 20 characters, or a prefix ending in *")
		}
	case "keywords":
		if r.Match == "" {
			r.Match = MatchWord
		}
		if r.Match != MatchWord && r.Match != MatchContains {
			return errors.New("match must be word or contains")
		}
		if normalizeText(r.Pattern) == "" || len(r.Pattern) > 100 || strings.ContainsAny(r.Pattern, "/:") {
			return errors.New("a keyword rule needs a word or phrase of up to 100 characters without slashes or colons")
		}
	default:
		return fmt.Errorf("no filter %q", kind)
	}
	return nil
}

func tidyList(in []string) []string {
	var out []string
	for _, s := range in {
		if s = strings.TrimSpace(s); s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

// Rules returns the rules of a kind, sorted by pattern.
func (f *Filters) Rules(kind string) ([]FilterRule, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	set, _, err := f.ruleSet(kind)
	if err != nil {
		return nil, err
	}
	out := make([]FilterRule, 0, len(set))
	for _, r := range set {
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID() < out[j].ID() })
	return out, nil
}

// Rule returns the rule of a kind with an id, nil for none.
func (f *Filters) Rule(kind, id string) *FilterRule {
	f.mu.RLock()
	defer f.mu.RUnlock()
	set, _, err := f.ruleSet(kind)
	if err != nil {
		return nil
	}
	if r, ok := set[ruleID(id)]; ok {
		c := *r
		return &c
	}
	return nil
}

// PutRule creates or replaces a rule (by its id). old is the id it replaces
// ("" for a new rule); a rule whose pattern changes moves to the new id.
func (f *Filters) PutRule(kind, old string, r FilterRule) error {
	if f.store == nil {
		return errors.New("no store")
	}
	if err := validRule(kind, &r); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	set, prefix, _ := f.ruleSet(kind)
	id := r.ID()
	old = ruleID(old)
	if _, exists := set[id]; exists && id != old {
		return fmt.Errorf("a rule for %q exists", r.Pattern)
	}
	if old != "" {
		if _, ok := set[old]; !ok {
			return errNoRule
		}
	}
	var del []string
	if old != "" && old != id {
		del = append(del, prefix+old)
	}
	if err := f.store.SetAll(map[string]any{prefix + id: &r}, del); err != nil {
		return err
	}
	if old != "" {
		delete(set, old)
	}
	set[id] = &r
	return nil
}

// errNoRule: there is no rule with that id.
var errNoRule = errors.New("no such rule")

// DeleteRule removes a rule of a kind.
func (f *Filters) DeleteRule(kind, id string) error {
	if f.store == nil {
		return errors.New("no store")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	set, prefix, err := f.ruleSet(kind)
	if err != nil {
		return err
	}
	id = ruleID(id)
	if _, ok := set[id]; !ok {
		return errNoRule
	}
	if err := f.store.DeleteKey(prefix + id); err != nil {
		return err
	}
	delete(set, id)
	return nil
}
