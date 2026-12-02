package ecs

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Inventory types are the *necessary* subset of the Dell ECS management API,
// not the full object dump. Bucket rows carry block_size and
// notification_size; namespace rows carry default_bucket_block_size plus
// namespace-level blockSize/notificationSize. Real ECS answers are XML with
// root <object_buckets> (rows in <object_bucket>) and <namespace>; an unset
// threshold is "-1" (also treated as unset: 0/missing/null).
//
// Quota thresholds (block_size / notification_size, bucket + namespace) are
// GiB in the ECS API (the UI takes GiB) and are normalized to bytes on parse
// via gibBytes so quota math against billing bytes is apples-to-apples.
// default_bucket_block_size is a different field (chunk size for new buckets,
// already bytes) and is kept as-is, positive-only. If lab traffic contradicts
// this, fix the unit in exactly one place: gibBytes below.

// BucketMeta is the necessary per-bucket inventory: the ECS-native quota
// thresholds (see the ECS UI Quota panel: "Block Access at" + "Send
// Notification at") plus the identity needed to tell buckets apart.
// Everything else (tags, search metadata, ACLs, …) is dropped.
//
// Quota modes from the UI map onto the two thresholds as:
//
//	Off                           → neither set
//	Notification Only at X         → notify only
//	Block Access Only at X         → block only
//	Block Access at X + Notify at Y → both set
//
// A threshold of 0/missing/null all mean "unset" — ECS has no 0-byte quota.
type BucketMeta struct {
	Name             string
	Namespace        string
	BlockSize        int64 // bytes
	NotificationSize int64 // bytes
	HasBlock         bool
	HasNotify        bool
	Owner            string
	VPool            string
	APIType          string
}

// QuotaMode derives the ECS UI quota mode from the two thresholds.
// One of: "off", "notify-only", "block-only", "block-notify".
func (b BucketMeta) QuotaMode() string {
	switch {
	case b.HasBlock && b.HasNotify:
		return "block-notify"
	case b.HasBlock:
		return "block-only"
	case b.HasNotify:
		return "notify-only"
	default:
		return "off"
	}
}

// NamespaceMeta is the necessary namespace inventory: identity, the
// default block size new buckets inherit, and the namespace-level block /
// notify thresholds when ECS reports them (positive only; "-1" means unset).
type NamespaceMeta struct {
	Name                  string
	ID                    string
	DefaultBucketBlock    int64 // bytes
	HasDefaultBucketBlock bool
	BlockSize             int64 // namespace-level blockSize, bytes
	HasBlock              bool
	NotificationSize      int64 // namespace-level notificationSize, bytes
	HasNotify             bool
}

const maxInventoryPages = 100

// gibBytes normalizes an ECS GiB threshold to bytes. Non-positive values
// (including the "-1" unset sentinel) report ok=false with a nil error:
// documented unset → quota off. A present positive value that cannot be
// represented as int64 bytes (overflow, NaN/Inf, rounds to zero) returns a
// non-nil error so callers fail the parse instead of silently treating a
// malformed threshold as quota-off.
func gibBytes(v float64) (int64, bool, error) {
	if v <= 0 {
		return 0, false, nil
	}
	bv, err := ToBytes(v, "GiB")
	if err != nil {
		return 0, false, fmt.Errorf("ecs: quota threshold %v GiB: %w", v, err)
	}
	if bv <= 0 {
		return 0, false, fmt.Errorf("ecs: quota threshold %v GiB is not representable in whole bytes", v)
	}
	return bv, true, nil
}

// BucketMetas lists buckets in a namespace:
//
//	GET /object/bucket?namespace={ns}[&marker=…][&limit=…]
//
// It follows marker pagination like billing and returns metas keyed by
// bucket name. A missing bucket list is empty, not an error.
func (c *Client) BucketMetas(ctx context.Context, namespace string) (map[string]BucketMeta, error) {
	ctx = ensurePollBudget(ctx)
	out := make(map[string]BucketMeta)
	seenMarkers := make(map[string]bool)
	marker := ""
	bucketRows := 0
	for page := 0; ; page++ {
		if page >= maxInventoryPages {
			return nil, fmt.Errorf("ecs: bucket list pagination exceeded %d pages", maxInventoryPages)
		}
		metas, next, err := c.fetchBucketPage(ctx, namespace, marker)
		if err != nil {
			return nil, err
		}
		if len(metas) > maxECSBucketsPerList-bucketRows {
			return nil, fmt.Errorf("ecs: bucket list exceeds %d-row limit", maxECSBucketsPerList)
		}
		if err := consumePollRows(ctx, len(metas)); err != nil {
			return nil, fmt.Errorf("ecs: bucket list: %w", err)
		}
		bucketRows += len(metas)
		if err := validatePaginationMarker(next); err != nil {
			return nil, fmt.Errorf("ecs: bucket list: %w", err)
		}
		for _, m := range metas {
			out[m.Name] = m
		}
		if next == "" {
			return out, nil
		}
		// A repeated non-empty marker means the server is paging
		// anomalously; returning a partial bucket list would let
		// callers prune buckets that still exist.
		if seenMarkers[next] {
			return nil, fmt.Errorf("ecs: bucket list pagination repeated marker %q; refusing partial result", next)
		}
		seenMarkers[next] = true
		marker = next
	}
}

// NamespaceMetaInfo fetches one namespace:
//
//	GET /object/namespaces/namespace/{ns}
func (c *Client) NamespaceMetaInfo(ctx context.Context, namespace string) (*NamespaceMeta, error) {
	ctx = ensurePollBudget(ctx)
	for attempt := 0; ; attempt++ {
		if attempt > 1 {
			return nil, fmt.Errorf("ecs: namespace info failed after retry")
		}
		u := fmt.Sprintf("%s/object/namespaces/namespace/%s", c.baseURL, url.PathEscape(namespace))
		body, ct, status, loc, err := c.doAuthedGET(ctx, u)
		if err != nil {
			return nil, err
		}
		switch {
		case status == http.StatusUnauthorized:
			c.invalidateToken()
			c.log("ecs: namespace info 401, re-login and retry")
			continue
		case status >= 300 && status < 400 && strings.Contains(loc, "/login"):
			c.invalidateToken()
			c.log("ecs: namespace info redirected to /login, re-login and retry")
			continue
		case status != http.StatusOK:
			return nil, fmt.Errorf("ecs: namespace info returned HTTP %d", status)
		}
		meta, err := ParseNamespaceMeta(body, ct)
		if err != nil {
			return nil, err
		}
		if err := consumePollRows(ctx, 1); err != nil {
			return nil, fmt.Errorf("ecs: namespace info: %w", err)
		}
		return meta, nil
	}
}

func (c *Client) fetchBucketPage(ctx context.Context, namespace, marker string) ([]BucketMeta, string, error) {
	for attempt := 0; ; attempt++ {
		if attempt > 1 {
			return nil, "", fmt.Errorf("ecs: bucket list failed after retry")
		}
		u := fmt.Sprintf("%s/object/bucket?namespace=%s", c.baseURL, url.QueryEscape(namespace))
		if marker != "" {
			u += "&marker=" + url.QueryEscape(marker)
		}
		body, ct, status, loc, err := c.doAuthedGET(ctx, u)
		if err != nil {
			return nil, "", err
		}
		switch {
		case status == http.StatusUnauthorized:
			c.invalidateToken()
			c.log("ecs: bucket list 401, re-login and retry")
			continue
		case status >= 300 && status < 400 && strings.Contains(loc, "/login"):
			c.invalidateToken()
			c.log("ecs: bucket list redirected to /login, re-login and retry")
			continue
		case status != http.StatusOK:
			return nil, "", fmt.Errorf("ecs: bucket list returned HTTP %d", status)
		}
		return ParseBucketList(body, ct)
	}
}

// doAuthedGET executes one GET with the cached token and returns the raw
// body, content type, status and Location header. Redirects are NOT followed
// (an expired token can 302 to /login and the caller must detect that).
func (c *Client) doAuthedGET(ctx context.Context, u string) ([]byte, string, int, string, error) {
	tok, err := c.Token(ctx)
	if err != nil {
		return nil, "", 0, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, "", 0, "", err
	}
	req.Header.Set(tokenHeader, tok)
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, "", 0, "", fmt.Errorf("ecs: inventory request: %w", err)
	}
	defer resp.Body.Close()
	body, err := readPollResponseBody(ctx, resp.Body)
	if err != nil {
		return nil, "", 0, "", fmt.Errorf("ecs: inventory body: %w", err)
	}
	return body, resp.Header.Get("Content-Type"), resp.StatusCode, resp.Header.Get("Location"), nil
}

// --- parsing ---

// ParseBucketList parses one bucket-list page. JSON envelope keys are
// tolerant (object_bucket / buckets / bucket); per-bucket size keys accept
// snake_case and camelCase, number or numeric string. XML is accepted when
// the content type says XML or the body starts with '<'.
func ParseBucketList(body []byte, contentType string) ([]BucketMeta, string, error) {
	trimmed := bytes.TrimLeft(body, " \t\r\n")
	if len(trimmed) > 0 && trimmed[0] == '<' && !strings.Contains(strings.ToLower(contentType), "json") {
		return parseBucketListXML(trimmed)
	}
	return parseBucketListJSON(trimmed)
}

func parseBucketListJSON(body []byte) ([]BucketMeta, string, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var env map[string]json.RawMessage
	if err := dec.Decode(&env); err != nil {
		return nil, "", fmt.Errorf("ecs: parse bucket list JSON: %w", err)
	}
	// Envelope may also be a bare array (defensive).
	var raws limitedRawMessages
	for _, k := range []string{"object_buckets", "object_bucket", "buckets", "bucket", "data", "items"} {
		if v, ok := env[k]; ok {
			if err := json.Unmarshal(v, &raws); err == nil {
				break
			} else if trimmed := bytes.TrimSpace(v); len(trimmed) > 0 && trimmed[0] == '[' {
				return nil, "", fmt.Errorf("ecs: parse bucket list JSON: %w", err)
			}
			// Single-object envelope (one bucket, not an array).
			var one json.RawMessage
			if err := json.Unmarshal(v, &one); err == nil {
				raws = limitedRawMessages{one}
				break
			}
		}
	}
	if raws == nil {
		// Try the whole body as an array.
		if err := json.Unmarshal(body, &raws); err != nil {
			return nil, "", nil // no recognisable bucket list: empty, not an error
		}
	}
	metas := make([]BucketMeta, 0, len(raws))
	for _, r := range raws {
		m, err := bucketMetaFromMap(r)
		if err != nil {
			return nil, "", err
		}
		if m.Name == "" {
			continue
		}
		metas = append(metas, m)
	}
	return metas, nextMarkerFromMap(env), nil
}

type limitedRawMessages []json.RawMessage

func (rows *limitedRawMessages) UnmarshalJSON(data []byte) error {
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		*rows = nil
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '[' {
		return fmt.Errorf("ecs: bucket rows must be an array")
	}
	for dec.More() {
		if len(*rows) >= maxECSBucketsPerList {
			return fmt.Errorf("ecs: bucket page exceeds %d-row limit", maxECSBucketsPerList)
		}
		var row json.RawMessage
		if err := dec.Decode(&row); err != nil {
			return err
		}
		*rows = append(*rows, row)
	}
	_, err = dec.Token()
	return err
}

func bucketMetaFromMap(raw json.RawMessage) (BucketMeta, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]json.RawMessage
	if err := dec.Decode(&m); err != nil {
		return BucketMeta{}, fmt.Errorf("ecs: bucket row: %w", err)
	}
	var b BucketMeta
	b.Name = strField(m, "name")
	b.Namespace = strField(m, "namespace")
	b.Owner = strField(m, "owner")
	b.VPool = strField(m, "vpool", "vPool", "replication_group")
	b.APIType = strField(m, "api_type", "apiType")
	if v, present, err := numField(m, "block_size", "blockSize"); err != nil {
		return BucketMeta{}, fmt.Errorf("ecs: bucket %q block_size: %w", b.Name, err)
	} else if present {
		bv, ok, err := gibBytes(v)
		if err != nil {
			return BucketMeta{}, fmt.Errorf("ecs: bucket %q block_size: %w", b.Name, err)
		}
		if ok {
			b.BlockSize, b.HasBlock = bv, true
		}
	}
	if v, present, err := numField(m, "notification_size", "notificationSize"); err != nil {
		return BucketMeta{}, fmt.Errorf("ecs: bucket %q notification_size: %w", b.Name, err)
	} else if present {
		bv, ok, err := gibBytes(v)
		if err != nil {
			return BucketMeta{}, fmt.Errorf("ecs: bucket %q notification_size: %w", b.Name, err)
		}
		if ok {
			b.NotificationSize, b.HasNotify = bv, true
		}
	}
	return b, nil
}

func nextMarkerFromMap(env map[string]json.RawMessage) string {
	for _, k := range []string{"next_marker", "NextMarker", "marker", "Marker", "nextMarker"} {
		if v, ok := env[k]; ok {
			var s string
			if json.Unmarshal(v, &s) == nil {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

func strField(m map[string]json.RawMessage, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			var s string
			if json.Unmarshal(v, &s) == nil {
				return s
			}
			// Non-string scalar (number/bool): render plainly.
			var n json.Number
			if json.Unmarshal(v, &n) == nil {
				return n.String()
			}
		}
	}
	return ""
}

// numField extracts a numeric threshold. The bool reports whether a key is
// present with a non-empty value; a present value that cannot be parsed as a
// number returns a non-nil error so callers fail enrichment instead of
// silently treating a malformed threshold as unset (quota off). Absent keys,
// JSON null and empty strings are unset: (0, false, nil).
func numField(m map[string]json.RawMessage, keys ...string) (float64, bool, error) {
	for _, k := range keys {
		v, ok := m[k]
		if !ok {
			continue
		}
		if bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			continue
		}
		var n json.Number
		if json.Unmarshal(v, &n) == nil {
			f, err := n.Float64()
			if err != nil {
				return 0, false, fmt.Errorf("value %q is not a number", n.String())
			}
			return f, true, nil
		}
		var s string
		if json.Unmarshal(v, &s) == nil {
			s = strings.TrimSpace(s)
			if s == "" {
				continue
			}
			f, err := strconv.ParseFloat(s, 64)
			if err != nil {
				return 0, false, err
			}
			return f, true, nil
		}
		return 0, false, fmt.Errorf("value %s is not a number", v)
	}
	return 0, false, nil
}

// ParseNamespaceMeta parses one namespace object. Only the necessary fields
// are extracted; everything else is ignored.
func ParseNamespaceMeta(body []byte, contentType string) (*NamespaceMeta, error) {
	trimmed := bytes.TrimLeft(body, " \t\r\n")
	if len(trimmed) > 0 && trimmed[0] == '<' && !strings.Contains(strings.ToLower(contentType), "json") {
		return parseNamespaceMetaXML(trimmed)
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var m map[string]json.RawMessage
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("ecs: parse namespace JSON: %w", err)
	}
	out := &NamespaceMeta{
		Name: strField(m, "name", "namespace"),
		ID:   strField(m, "id"),
	}
	if v, present, err := numField(m, "default_bucket_block_size", "defaultBucketBlockSize"); err != nil {
		return nil, fmt.Errorf("ecs: namespace %q default_bucket_block_size: %w", out.Name, err)
	} else if present && v > 0 {
		out.DefaultBucketBlock, out.HasDefaultBucketBlock = int64(v), true
	}
	if v, present, err := numField(m, "block_size", "blockSize"); err != nil {
		return nil, fmt.Errorf("ecs: namespace %q block_size: %w", out.Name, err)
	} else if present {
		bv, ok, err := gibBytes(v)
		if err != nil {
			return nil, fmt.Errorf("ecs: namespace %q block_size: %w", out.Name, err)
		}
		if ok {
			out.BlockSize, out.HasBlock = bv, true
		}
	}
	if v, present, err := numField(m, "notification_size", "notificationSize"); err != nil {
		return nil, fmt.Errorf("ecs: namespace %q notification_size: %w", out.Name, err)
	} else if present {
		bv, ok, err := gibBytes(v)
		if err != nil {
			return nil, fmt.Errorf("ecs: namespace %q notification_size: %w", out.Name, err)
		}
		if ok {
			out.NotificationSize, out.HasNotify = bv, true
		}
	}
	if out.Name == "" {
		return nil, fmt.Errorf("ecs: namespace info missing name")
	}
	return out, nil
}

// --- XML fallback (ECS answers XML unless Accept: application/json wins) ---

type xmlBucketMeta struct {
	Name             string `xml:"name"`
	Namespace        string `xml:"namespace"`
	BlockSize        string `xml:"block_size"`
	NotificationSize string `xml:"notification_size"`
	Owner            string `xml:"owner"`
	VPool            string `xml:"vpool"`
	APIType          string `xml:"api_type"`
}

type xmlBucketList struct {
	Buckets    []xmlBucketMeta `xml:"object_bucket"`
	AltBuckets []xmlBucketMeta `xml:"bucket"`
	NextMarker string          `xml:"next_marker"`
}

func (l *xmlBucketList) UnmarshalXML(dec *xml.Decoder, start xml.StartElement) error {
	for {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		switch node := tok.(type) {
		case xml.StartElement:
			switch node.Name.Local {
			case "object_bucket", "bucket":
				if len(l.Buckets)+len(l.AltBuckets) >= maxECSBucketsPerList {
					return fmt.Errorf("ecs: bucket page exceeds %d-row limit", maxECSBucketsPerList)
				}
				var row xmlBucketMeta
				if err := dec.DecodeElement(&row, &node); err != nil {
					return err
				}
				if node.Name.Local == "object_bucket" {
					l.Buckets = append(l.Buckets, row)
				} else {
					l.AltBuckets = append(l.AltBuckets, row)
				}
			case "next_marker":
				if err := dec.DecodeElement(&l.NextMarker, &node); err != nil {
					return err
				}
			default:
				if err := dec.Skip(); err != nil {
					return err
				}
			}
		case xml.EndElement:
			if node.Name == start.Name {
				return nil
			}
		}
	}
}

type xmlNamespaceMeta struct {
	XMLName      xml.Name `xml:"namespace"`
	Name         string   `xml:"name"`
	ID           string   `xml:"id"`
	DefaultBlock string   `xml:"default_bucket_block_size"`
	// Real ECS also reports namespace-level thresholds in camelCase;
	// snake_case variants are accepted defensively.
	BlockSize        string `xml:"blockSize"`
	BlockSizeSnake   string `xml:"block_size"`
	NotificationSize string `xml:"notificationSize"`
	NotifySizeSnake  string `xml:"notification_size"`
}

func parseBucketListXML(body []byte) ([]BucketMeta, string, error) {
	var l xmlBucketList
	if err := xml.Unmarshal(body, &l); err != nil {
		return nil, "", fmt.Errorf("ecs: parse bucket list XML: %w", err)
	}
	rows := append(l.Buckets, l.AltBuckets...)
	metas := make([]BucketMeta, 0, len(rows))
	for _, r := range rows {
		if strings.TrimSpace(r.Name) == "" {
			continue
		}
		m := BucketMeta{Name: strings.TrimSpace(r.Name), Namespace: strings.TrimSpace(r.Namespace),
			Owner: strings.TrimSpace(r.Owner), VPool: strings.TrimSpace(r.VPool), APIType: strings.TrimSpace(r.APIType)}
		if s := strings.TrimSpace(r.BlockSize); s != "" {
			v, err := strconv.ParseFloat(s, 64)
			if err != nil {
				return nil, "", fmt.Errorf("ecs: bucket %q block_size: %w", m.Name, err)
			}
			bv, ok, err := gibBytes(v)
			if err != nil {
				return nil, "", fmt.Errorf("ecs: bucket %q block_size: %w", m.Name, err)
			}
			if ok {
				m.BlockSize, m.HasBlock = bv, true
			}
		}
		if s := strings.TrimSpace(r.NotificationSize); s != "" {
			v, err := strconv.ParseFloat(s, 64)
			if err != nil {
				return nil, "", fmt.Errorf("ecs: bucket %q notification_size: %w", m.Name, err)
			}
			bv, ok, err := gibBytes(v)
			if err != nil {
				return nil, "", fmt.Errorf("ecs: bucket %q notification_size: %w", m.Name, err)
			}
			if ok {
				m.NotificationSize, m.HasNotify = bv, true
			}
		}
		metas = append(metas, m)
	}
	return metas, strings.TrimSpace(l.NextMarker), nil
}

func parseNamespaceMetaXML(body []byte) (*NamespaceMeta, error) {
	var n xmlNamespaceMeta
	if err := xml.Unmarshal(body, &n); err != nil {
		return nil, fmt.Errorf("ecs: parse namespace XML: %w", err)
	}
	out := &NamespaceMeta{Name: strings.TrimSpace(n.Name), ID: strings.TrimSpace(n.ID)}
	if s := strings.TrimSpace(n.DefaultBlock); s != "" {
		v, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return nil, fmt.Errorf("ecs: namespace %q default_bucket_block_size: %w", out.Name, err)
		}
		if v > 0 {
			out.DefaultBucketBlock, out.HasDefaultBucketBlock = int64(v), true
		}
	}
	for _, s := range []string{strings.TrimSpace(n.BlockSize), strings.TrimSpace(n.BlockSizeSnake)} {
		if s == "" {
			continue
		}
		v, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return nil, fmt.Errorf("ecs: namespace %q blockSize: %w", out.Name, err)
		}
		bv, ok, err := gibBytes(v)
		if err != nil {
			return nil, fmt.Errorf("ecs: namespace %q blockSize: %w", out.Name, err)
		}
		if ok {
			out.BlockSize, out.HasBlock = bv, true
			break
		}
	}
	for _, s := range []string{strings.TrimSpace(n.NotificationSize), strings.TrimSpace(n.NotifySizeSnake)} {
		if s == "" {
			continue
		}
		v, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return nil, fmt.Errorf("ecs: namespace %q notificationSize: %w", out.Name, err)
		}
		bv, ok, err := gibBytes(v)
		if err != nil {
			return nil, fmt.Errorf("ecs: namespace %q notificationSize: %w", out.Name, err)
		}
		if ok {
			out.NotificationSize, out.HasNotify = bv, true
			break
		}
	}
	if out.Name == "" {
		return nil, fmt.Errorf("ecs: namespace info missing name")
	}
	return out, nil
}
