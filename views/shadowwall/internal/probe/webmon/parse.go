package webmon

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Parsing policy (mirrors the field names the old readers extract, and is
// stricter about garbage than their swallow-to-zero style):
//
//   - unknown fields are ignored (forward compatible),
//   - explicit null and absent fields are the same: value stays nil/zero,
//   - a recognized field with a garbage value (wrong type, fractional or
//     negative count) fails the whole endpoint with KindMalformed,
//   - numeric strings are accepted for numbers (Python int()/float()
//     leniency in the old readers),
//   - garbage never panics: every decoder returns a typed error.

// decodeSummary parses one analytics/summary body into out (SiteStats fields
// only; identity is stamped by the caller).
func decodeSummary(body []byte, out *SiteStats) error {
	root, err := unmarshalObject(body)
	if err != nil {
		return err
	}
	raw, ok := root["summary"]
	if !ok || isJSONNull(raw) {
		return nil // valid-empty: OK stays false
	}
	summary, err := objectField("summary", raw)
	if err != nil {
		return err
	}
	if len(summary) == 0 {
		return nil // valid-empty: OK stays false
	}
	if pv, ok := summary["pageviews"]; ok && !isJSONNull(pv) {
		m, err := objectField("pageviews", pv)
		if err != nil {
			return err
		}
		if out.ViewsToday, err = optCount("pageviews.today", m["today"]); err != nil {
			return err
		}
		if out.Views24h, err = optCount("pageviews.24h", m["24h"]); err != nil {
			return err
		}
		if out.Views7d, err = optCount("pageviews.7d", m["7d"]); err != nil {
			return err
		}
		if out.Views30d, err = optCount("pageviews.30d", m["30d"]); err != nil {
			return err
		}
	}
	if un, ok := summary["uniques"]; ok && !isJSONNull(un) {
		m, err := objectField("uniques", un)
		if err != nil {
			return err
		}
		if out.Uniques24h, err = optCount("uniques.24h", m["24h"]); err != nil {
			return err
		}
		if out.Uniques7d, err = optCount("uniques.7d", m["7d"]); err != nil {
			return err
		}
		if out.Uniques30d, err = optCount("uniques.30d", m["30d"]); err != nil {
			return err
		}
	}
	if tp, ok := summary["top_pages"]; ok && !isJSONNull(tp) {
		m, err := objectField("top_pages", tp)
		if err != nil {
			return err
		}
		if d7, ok := m["7d"]; ok && !isJSONNull(d7) {
			rows, err := arrayField("top_pages.7d", d7)
			if err != nil {
				return err
			}
			if len(rows) > 0 {
				first, err := objectField("top_pages.7d[0]", rows[0])
				if err != nil {
					return err
				}
				label, err := optText("top_pages.7d[0].label", first["label"])
				if err != nil {
					return err
				}
				views, err := optCount("top_pages.7d[0].views", first["views"])
				if err != nil {
					return err
				}
				out.TopPath = label
				out.TopPathViews = views
			}
		}
	}
	if ga, ok := summary["generatedAt"]; ok && !isJSONNull(ga) {
		text, err := optText("summary.generatedAt", ga)
		if err != nil {
			return err
		}
		out.GeneratedAt = text
	}
	out.OK = true
	return nil
}

// decodeGeo parses the geo endpoint body (geo.countries rows).
func decodeGeo(body []byte, out *GeoStats) error {
	root, err := unmarshalObject(body)
	if err != nil {
		return err
	}
	raw, ok := root["geo"]
	if !ok || isJSONNull(raw) {
		return nil // valid-empty: OK stays false
	}
	geo, err := objectField("geo", raw)
	if err != nil {
		return err
	}
	if len(geo) == 0 {
		return nil // valid-empty: OK stays false
	}
	if rowsRaw, ok := geo["countries"]; ok && !isJSONNull(rowsRaw) {
		rows, err := arrayField("geo.countries", rowsRaw)
		if err != nil {
			return err
		}
		for i, rowRaw := range rows {
			row, err := objectField(fmt.Sprintf("geo.countries[%d]", i), rowRaw)
			if err != nil {
				return err
			}
			code, err := optText("geo.countries.country", row["country"])
			if err != nil {
				return err
			}
			pv, err := optCount("geo.countries.pageviews", row["pageviews"])
			if err != nil {
				return err
			}
			out.TopCountries = append(out.TopCountries, CountryStat{
				Country:   countryLabel(code),
				PageViews: derefInt(pv),
			})
		}
	}
	out.OK = true
	return nil
}

// mediaBody is one parsed media endpoint body (days=365 and days=1 share it).
type mediaBody struct {
	totals          struct{ playsAllTime, playsWindow, downloadsAllTime, downloadsWindow *int64 }
	topRelease      string
	topReleasePlays *int64
	ok              bool
}

// decodeMediaBody parses one analytics/media body.
func decodeMediaBody(body []byte) (mediaBody, error) {
	var mb mediaBody
	root, err := unmarshalObject(body)
	if err != nil {
		return mb, err
	}
	raw, ok := root["media"]
	if !ok || isJSONNull(raw) {
		return mb, nil // valid-empty: ok stays false
	}
	media, err := objectField("media", raw)
	if err != nil {
		return mb, err
	}
	if len(media) == 0 {
		return mb, nil // valid-empty: ok stays false
	}
	if tot, ok := media["totals"]; ok && !isJSONNull(tot) {
		m, err := objectField("media.totals", tot)
		if err != nil {
			return mb, err
		}
		if mb.totals.playsAllTime, err = optCount("totals.plays_all_time", m["plays_all_time"]); err != nil {
			return mb, err
		}
		if mb.totals.playsWindow, err = optCount("totals.plays_window", m["plays_window"]); err != nil {
			return mb, err
		}
		if mb.totals.downloadsAllTime, err = optCount("totals.downloads_all_time", m["downloads_all_time"]); err != nil {
			return mb, err
		}
		if mb.totals.downloadsWindow, err = optCount("totals.downloads_window", m["downloads_window"]); err != nil {
			return mb, err
		}
	}
	if tr, ok := media["top_releases"]; ok && !isJSONNull(tr) {
		rows, err := arrayField("media.top_releases", tr)
		if err != nil {
			return mb, err
		}
		if len(rows) > 0 {
			first, err := objectField("top_releases[0]", rows[0])
			if err != nil {
				return mb, err
			}
			label, err := optText("top_releases[0].label", first["label"])
			if err != nil {
				return mb, err
			}
			plays, err := optCount("top_releases[0].plays", first["plays"])
			if err != nil {
				return mb, err
			}
			mb.topRelease = label
			mb.topReleasePlays = plays
		}
	}
	mb.ok = true
	return mb, nil
}

// decodeMedia365 folds the days=365 call into out (window totals + top
// release).
func decodeMedia365(body []byte, out *MediaStats) error {
	mb, err := decodeMediaBody(body)
	if err != nil {
		return err
	}
	out.OK = mb.ok
	out.PlaysAllTime = mb.totals.playsAllTime
	out.PlaysWindow = mb.totals.playsWindow
	out.DownloadsAllTime = mb.totals.downloadsAllTime
	out.DownloadsWindow = mb.totals.downloadsWindow
	out.TopRelease = mb.topRelease
	out.TopReleasePlays = mb.topReleasePlays
	return nil
}

// decodeMedia1 folds the days=1 call into out (true 24h plays).
func decodeMedia1(body []byte, out *MediaStats) error {
	mb, err := decodeMediaBody(body)
	if err != nil {
		return err
	}
	out.DayOK = mb.ok
	out.Plays24h = mb.totals.playsWindow
	return nil
}

// decodeCrypto parses the support/crypto-donations body: per-method amount
// lines (donationCount / historicalUsdtValue), optional donation lines and an
// optional "last" payment line (payments.py:12-40,58).
func decodeCrypto(body []byte, out *PaymentsStats) error {
	root, err := unmarshalObject(body)
	if err != nil {
		return err
	}
	raw, ok := root["crypto"]
	if !ok || isJSONNull(raw) {
		return nil // valid-empty: OK stays false
	}
	crypto, err := objectField("crypto", raw)
	if err != nil {
		return err
	}
	if len(crypto) == 0 {
		return nil // valid-empty: OK stays false
	}
	if ms, ok := crypto["methods"]; ok && !isJSONNull(ms) {
		rows, err := arrayField("crypto.methods", ms)
		if err != nil {
			return err
		}
		for i, rowRaw := range rows {
			row, err := objectField(fmt.Sprintf("crypto.methods[%d]", i), rowRaw)
			if err != nil {
				return err
			}
			label := ""
			for _, key := range []string{"label", "name", "method", "methodKey"} {
				v, ok := row[key]
				if !ok || isJSONNull(v) {
					continue
				}
				text, err := optText("crypto.methods."+key, v)
				if err != nil {
					return err
				}
				label = text
				break
			}
			count, err := optCount("crypto.methods.donationCount", row["donationCount"])
			if err != nil {
				return err
			}
			usdt, err := optMoney("crypto.methods.historicalUsdtValue", row["historicalUsdtValue"])
			if err != nil {
				return err
			}
			cm := CryptoMethod{
				Label:               label,
				DonationCount:       derefInt(count),
				HistoricalUsdtValue: usdt,
			}
			if v, ok := row["lastReceivedAt"]; ok && !isJSONNull(v) {
				text, err := optText("crypto.methods.lastReceivedAt", v)
				if err != nil {
					return err
				}
				// Tolerant like payments.py:_timestamp: unparseable stays zero.
				if ts, ok := parseTimestamp(text); ok {
					cm.LastAt = ts
				}
			}
			out.Methods = append(out.Methods, cm)
			out.Count += cm.DonationCount
			out.UsdtValue += cm.HistoricalUsdtValue
		}
	}
	if lines, ok := crypto["donations"]; ok && !isJSONNull(lines) {
		rows, err := arrayField("crypto.donations", lines)
		if err != nil {
			return err
		}
		for i, rowRaw := range rows {
			line, err := parsePaymentLine(fmt.Sprintf("crypto.donations[%d]", i), rowRaw)
			if err != nil {
				return err
			}
			out.Lines = append(out.Lines, line)
		}
	}
	if last, ok := crypto["last"]; ok && !isJSONNull(last) {
		line, err := parsePaymentLine("crypto.last", last)
		if err != nil {
			return err
		}
		out.Last = &line
	}
	out.OK = true
	return nil
}

// parsePaymentLine parses one {amount, currency, country, when} line with an
// optional timestamp (ts/timestamp/at, or an ISO `when`). Timestamps are
// tolerant like the old `_timestamp` (unparseable -> At stays zero); the raw
// `when` text is always kept.
func parsePaymentLine(name string, raw json.RawMessage) (PaymentLine, error) {
	var line PaymentLine
	row, err := objectField(name, raw)
	if err != nil {
		return line, err
	}
	if line.Amount, err = optText(name+".amount", row["amount"]); err != nil {
		return line, err
	}
	if line.Currency, err = optText(name+".currency", row["currency"]); err != nil {
		return line, err
	}
	if line.Country, err = optText(name+".country", row["country"]); err != nil {
		return line, err
	}
	if line.When, err = optText(name+".when", row["when"]); err != nil {
		return line, err
	}
	for _, key := range []string{"ts", "timestamp", "at"} {
		v, ok := row[key]
		if !ok || isJSONNull(v) {
			continue
		}
		text, err := optText(name+"."+key, v)
		if err != nil {
			return line, err
		}
		if t, ok := parseTimestamp(text); ok {
			line.At = t
		}
		break
	}
	if line.At.IsZero() {
		if t, ok := parseTimestamp(line.When); ok {
			line.At = t
		}
	}
	return line, nil
}

// timestampLayouts mirrors the old `datetime.fromisoformat` tolerance
// (payments.py:_timestamp) plus date-only stamps.
var timestampLayouts = []string{
	time.RFC3339,
	"2006-01-02T15:04:05",
	"2006-01-02 15:04:05",
	"2006-01-02",
}

func parseTimestamp(text string) (time.Time, bool) {
	text = strings.TrimSpace(text)
	if text == "" {
		return time.Time{}, false
	}
	for _, layout := range timestampLayouts {
		if t, err := time.Parse(layout, text); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// computeAges stamps payment/donation line and method ages from now (zero
// age for future stamps, like the old `_age_from_session` clamp).
func computeAges(now time.Time, p *PaymentsStats) {
	for i := range p.Methods {
		if !p.Methods[i].LastAt.IsZero() {
			p.Methods[i].Age = ageOf(now, p.Methods[i].LastAt)
		}
	}
	for i := range p.Lines {
		if !p.Lines[i].At.IsZero() {
			p.Lines[i].Age = ageOf(now, p.Lines[i].At)
		}
	}
	if p.Last != nil && !p.Last.At.IsZero() {
		p.Last.Age = ageOf(now, p.Last.At)
	}
}

func ageOf(now, at time.Time) time.Duration {
	if d := now.Sub(at); d > 0 {
		return d
	}
	return 0
}

// countryLabel is the old `_country_label` mapping (_websites.py:407-414):
// blank and "ZZ" (GeoIP unresolved) present as UNKNOWN.
func countryLabel(code string) string {
	c := strings.TrimSpace(code)
	c = strings.ToUpper(c)
	if c == "" || c == "ZZ" {
		return "UNKNOWN"
	}
	return c
}

// --- JSON helpers (garbage -> error, never panic) ---

// unmarshalObject requires a JSON object body and returns its raw fields.
func unmarshalObject(body []byte) (map[string]json.RawMessage, error) {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return nil, errors.New("empty body")
	}
	if !strings.HasPrefix(trimmed, "{") {
		return nil, errors.New("body is not a JSON object")
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, err
	}
	return m, nil
}

// objectField requires a JSON object value.
func objectField(name string, raw json.RawMessage) (map[string]json.RawMessage, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return nil, fmt.Errorf("%s is not an object", name)
	}
	return m, nil
}

// arrayField requires a JSON array value.
func arrayField(name string, raw json.RawMessage) ([]json.RawMessage, error) {
	var rows []json.RawMessage
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, fmt.Errorf("%s is not an array", name)
	}
	return rows, nil
}

func isJSONNull(raw json.RawMessage) bool {
	return strings.TrimSpace(string(raw)) == "null"
}

// optCount parses a non-negative integer field: absent/null -> nil; JSON
// numbers must be integral; numeric strings parse like Python int(); anything
// else (bool, object, array, fraction, negative) is garbage.
func optCount(name string, raw json.RawMessage) (*int64, error) {
	if len(raw) == 0 || isJSONNull(raw) {
		return nil, nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	switch t := v.(type) {
	case float64:
		if t < 0 || t != math.Trunc(t) || t > math.MaxInt64 {
			return nil, fmt.Errorf("%s: not a count: %s", name, raw)
		}
		n := int64(t)
		return &n, nil
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(t), 10, 64)
		if err != nil || n < 0 {
			return nil, fmt.Errorf("%s: not a count: %q", name, t)
		}
		return &n, nil
	default:
		return nil, fmt.Errorf("%s: not a count: %s", name, raw)
	}
}

// optMoney parses a non-negative money value (float) like the old
// float(...) coercion; garbage fails the endpoint.
func optMoney(name string, raw json.RawMessage) (float64, error) {
	if len(raw) == 0 || isJSONNull(raw) {
		return 0, nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	switch t := v.(type) {
	case float64:
		if t < 0 || math.IsNaN(t) || math.IsInf(t, 0) {
			return 0, fmt.Errorf("%s: not a money value: %s", name, raw)
		}
		return t, nil
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		if err != nil || f < 0 {
			return 0, fmt.Errorf("%s: not a money value: %q", name, t)
		}
		return f, nil
	default:
		return 0, fmt.Errorf("%s: not a money value: %s", name, raw)
	}
}

// optText parses a display-text field: strings pass through, numbers are
// stringified (the old _public_text str()s anything), other types are garbage.
func optText(name string, raw json.RawMessage) (string, error) {
	if len(raw) == 0 || isJSONNull(raw) {
		return "", nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", fmt.Errorf("%s: %w", name, err)
	}
	switch t := v.(type) {
	case string:
		return t, nil
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64), nil
	default:
		return "", fmt.Errorf("%s: not text: %s", name, raw)
	}
}

func derefInt(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}
