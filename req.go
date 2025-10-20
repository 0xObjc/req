package req

import (
    "bytes"
    "fmt"
    "net/http"
    "net/url"
    "sort"
)

type kv struct {
    Key   string
    Value string
}

// KV represents a single key-value pair used by ordered form/query APIs.
// It is exported to allow users to construct strictly ordered pairs,
// including duplicate keys.
type KV struct {
    Key   string
    Value string
}

// OrderedPairs is an alias for a list of KV pairs that preserves insertion order.
type OrderedPairs []KV

// encodeOrderedPairs encodes OrderedPairs into a URL-encoded query string
// without reordering keys or values. Keys may repeat and order is preserved.
func encodeOrderedPairs(pairs OrderedPairs) string {
    if len(pairs) == 0 {
        return ""
    }
    var b bytes.Buffer
    for i, kv := range pairs {
        if i > 0 {
            b.WriteByte('&')
        }
        b.WriteString(url.QueryEscape(kv.Key))
        b.WriteByte('=')
        b.WriteString(url.QueryEscape(kv.Value))
    }
    return b.String()
}

// PairsFromMap converts a map to ordered pairs according to the provided order.
// When order is provided, keys are emitted in that order if present in the map.
// Any keys not listed in order are appended at the end in lexical (dictionary) order
// for stable output.
func PairsFromMap(m map[string]string, order []string) []KV {
    if len(m) == 0 {
        return nil
    }
    var pairs []KV
    seen := make(map[string]bool)
    // emit according to order
    for _, k := range order {
        if v, ok := m[k]; ok {
            pairs = append(pairs, KV{Key: k, Value: v})
            seen[k] = true
        }
    }
    // collect remaining keys
    var rest []string
    for k := range m {
        if !seen[k] {
            rest = append(rest, k)
        }
    }
    sort.Strings(rest)
    for _, k := range rest {
        pairs = append(pairs, KV{Key: k, Value: m[k]})
    }
    return pairs
}

// ContentDisposition represents parameters in `Content-Disposition`
// MIME header of multipart request.
type ContentDisposition struct {
    kv []kv
}

// Add adds a new key-value pair of Content-Disposition
func (c *ContentDisposition) Add(key, value string) *ContentDisposition {
    c.kv = append(c.kv, kv{Key: key, Value: value})
    return c
}

func (c *ContentDisposition) string() string {
    if c == nil {
        return ""
    }
    s := ""
    for _, kv := range c.kv {
        s += fmt.Sprintf("; %s=%q", kv.Key, kv.Value)
    }
    return s
}

// FileUpload represents a "form-data" multipart
type FileUpload struct {
    // "name" parameter in `Content-Disposition`
    ParamName string
    // "filename" parameter in `Content-Disposition`
    FileName string
    // The file to be uploaded.
    GetFileContent GetContentFunc
    // Optional file length in bytes.
    FileSize int64
    // Optional Content-Type
    ContentType string

    // Optional extra ContentDisposition parameters.
    // According to the HTTP specification, this should be nil,
    // but some servers may not follow the specification and
    // requires `Content-Disposition` parameters more than just
    // "name" and "filename".
    ExtraContentDisposition *ContentDisposition
}

// UploadInfo is the information for each UploadCallback call.
type UploadInfo struct {
    // parameter name in multipart upload
    ParamName string
    // filename in multipart upload
    FileName string
    // total file length in bytes.
    FileSize int64
    // uploaded file length in bytes.
    UploadedSize int64
}

// UploadCallback is the callback which will be invoked during
// multipart upload.
type UploadCallback func(info UploadInfo)

// DownloadInfo is the information for each DownloadCallback call.
type DownloadInfo struct {
    // Response is the corresponding Response during download.
    Response *Response
    // downloaded body length in bytes.
    DownloadedSize int64
}

// DownloadCallback is the callback which will be invoked during
// response body download.
type DownloadCallback func(info DownloadInfo)

func cloneSlice[T any](s []T) []T {
    if len(s) == 0 {
        return nil
    }
    ss := make([]T, len(s))
    copy(ss, s)
    return ss
}

func cloneUrlValues(v url.Values) url.Values {
    if v == nil {
        return nil
    }
    vv := make(url.Values)
    for key, values := range v {
        for _, value := range values {
            vv.Add(key, value)
        }
    }
    return vv
}

func cloneMap(h map[string]string) map[string]string {
    if h == nil {
        return nil
    }
    m := make(map[string]string)
    for k, v := range h {
        m[k] = v
    }
    return m
}

// convertHeaderToString converts http header to a string.
func convertHeaderToString(h http.Header) string {
    if h == nil {
        return ""
    }
    buf := new(bytes.Buffer)
    h.Write(buf)
    return buf.String()
}
