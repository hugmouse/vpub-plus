// Package customBlackfriday is a customized version of the Blackfriday Markdown renderer
// that routes every image through the vpub image proxy service.
//
// Image URLs are resolved in two stages:
//
//  1. Markdown image nodes (![alt](url)) are rewritten while the AST is walked,
//     before bluemonday runs.
//  2. Raw HTML <img> tags are rewritten in the sanitized output, because
//     blackfriday passes them through untouched.
//
// In both stages only absolute http(s) URLs are proxied, becoming
// "/image-proxy?url=<query-escaped url>". Everything else — relative paths,
// protocol-relative URLs, non-http(s) schemes, opaque URLs, empty hosts — is
// neutralized, as is an already-proxied URL whose inner target is not a plain
// http(s) URL. Already-canonical proxy URLs are left alone so they are never
// proxied twice.
//
// To see source code of image proxy, check /web/handler/image_proxy.go
package customBlackfriday

import (
	"bytes"
	"crypto/sha256"
	"io"
	"net/url"
	"strings"
	"sync"
	"time"
	"unsafe"
	"vpub/syntax"

	"github.com/microcosm-cc/bluemonday"
	"github.com/russross/blackfriday/v2"
	"golang.org/x/net/html"
)

const cacheTTL = 5 * time.Minute
const cleanupInterval = 1 * time.Minute

const aboutInvalidURL = "about:invalid"

var (
	imageProxyPath, imageProxyQueryPrefix, imageProxyQueryParam = parseImageProxyBase(syntax.ImageProxyURLBase)
	imageProxyBaseURL                                           = imageProxyPath + "?" + imageProxyQueryPrefix
	ugcPolicy                                                   = bluemonday.UGCPolicy()
	rendererCache                                               sync.Map
)

const (
	maxPrealloc  = 1 << 20
	maxPooledBuf = 64 << 10
)

var renderedBufferPool = sync.Pool{
	New: func() any {
		return new(bytes.Buffer)
	},
}

type cacheEntry struct {
	data      string
	timestamp time.Time
}

func init() {
	go startCacheCleanup()
}

func startCacheCleanup() {
	ticker := time.NewTicker(cleanupInterval)
	for range ticker.C {
		cleanupCache()
	}
}

func cleanupCache() {
	now := time.Now()
	rendererCache.Range(func(key, value any) bool {
		if entry, ok := value.(cacheEntry); ok {
			if now.Sub(entry.timestamp) > cacheTTL {
				rendererCache.Delete(key)
			}
		}
		return true
	})
}

type BlackfridayRenderer struct{}

type imageProxyRenderer struct {
	blackfriday.Renderer
}

func (r *imageProxyRenderer) RenderNode(w io.Writer, node *blackfriday.Node, entering bool) blackfriday.WalkStatus {
	if node.Type == blackfriday.Image && entering {
		if rewritten, changed := rewriteImageURL(string(node.Destination)); changed {
			node.Destination = []byte(rewritten)
		}
	}
	return r.Renderer.RenderNode(w, node, entering)
}

func parseImageProxyBase(base string) (path, queryPrefix, queryParam string) {
	u, err := url.Parse(base)
	if err != nil || u.Path == "" {
		return "/image-proxy", "url=", "url"
	}
	param := "url"
	if u.RawQuery != "" {
		first, _, _ := strings.Cut(u.RawQuery, "&")
		if key, _, ok := strings.Cut(first, "="); ok && key != "" {
			param = key
		}
	}
	return u.Path, param + "=", param
}

func isCanonicalProxyURL(raw string) bool {
	if !strings.HasPrefix(raw, imageProxyBaseURL) {
		return false
	}
	s := raw[len(imageProxyBaseURL):]
	switch {
	case strings.HasPrefix(s, "https%3A%2F%2F"):
		s = s[len("https%3A%2F%2F"):]
	case strings.HasPrefix(s, "http%3A%2F%2F"):
		s = s[len("http%3A%2F%2F"):]
	default:
		return false
	}

	host := 0
	for host < len(s) && (isASCIIAlnum(s[host]) || s[host] == '.' || s[host] == '-') {
		host++
	}
	if host == 0 || !isASCIIAlnum(s[0]) {
		return false
	}

	for i := host; i < len(s); i++ {
		c := s[i]
		if c == '%' {
			if i+2 >= len(s) || s[i+1] != '2' || s[i+2] != 'F' {
				return false
			}
			i += 2
			continue
		}
		if !isUnreserved(c) {
			return false
		}
	}
	return true
}

func isASCIIAlnum(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

func isUnreserved(c byte) bool {
	return isASCIIAlnum(c) || c == '-' || c == '_' || c == '.' || c == '~'
}

func hasRawImgTag(s string) bool {
	for i := 0; i+4 <= len(s); i++ {
		if s[i] == '<' && lowerASCII(s[i+1]) == 'i' && lowerASCII(s[i+2]) == 'm' && lowerASCII(s[i+3]) == 'g' {
			return true
		}
	}
	return false
}

func lowerASCII(c byte) byte {
	if c >= 'A' && c <= 'Z' {
		return c + ('a' - 'A')
	}
	return c
}

// rewriteImageURL resolves raw into a canonical /image-proxy?url=... URL or
// "about:invalid", reporting whether the returned value differs from raw.
func rewriteImageURL(raw string) (string, bool) {
	if raw == aboutInvalidURL || isCanonicalProxyURL(raw) {
		return raw, false
	}
	return rewriteImageURLFull(raw)
}

func rewriteImageURLFull(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return aboutInvalidURL, raw != aboutInvalidURL
	}

	u, err := url.Parse(trimmed)
	if err != nil {
		return aboutInvalidURL, raw != aboutInvalidURL
	}

	target, ok := resolveProxiedImageTarget(u)
	if !ok {
		return aboutInvalidURL, raw != aboutInvalidURL
	}

	proxied := imageProxyBaseURL + url.QueryEscape(target)
	return proxied, proxied != raw
}

func canonicalHTTPURL(u *url.URL) (string, bool) {
	if u == nil {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Opaque != "" || u.Hostname() == "" {
		return "", false
	}
	u.Scheme = scheme
	s := u.String()
	reparsed, err := url.Parse(s)
	if err != nil || reparsed.Scheme != scheme || reparsed.Opaque != "" || reparsed.Hostname() == "" {
		return "", false
	}
	return s, true
}

func resolveProxiedImageTarget(u *url.URL) (string, bool) {
	if target, ok := canonicalHTTPURL(u); ok {
		return target, true
	}

	switch {
	case u.Scheme == "" && u.Opaque == "" && u.Host != "" && u.Hostname() != "":
		// Protocol-relative URLs (//host/path) are external fetches; upgrade to
		// https and validate the round-tripped URL before proxying.
		u.Scheme = "https"
		return canonicalHTTPURL(u)

	case u.Scheme == "" && u.Opaque == "" && u.User == nil && u.Host == "" && u.Path == imageProxyPath:
		q, err := url.ParseQuery(u.RawQuery)
		if err != nil {
			return "", false
		}
		rawTarget := q.Get(imageProxyQueryParam)
		if rawTarget == "" {
			return "", false
		}
		parsed, err := url.Parse(rawTarget)
		if err != nil {
			return "", false
		}
		return canonicalHTTPURL(parsed)

	default:
		return "", false
	}
}

// rewriteSanitizedImages rewrites the src attribute of every <img> in
// sanitizedHTML. On return, the only src values left in the output are
// canonical proxy URLs: anything that does not resolve to a plain http(s)
// target has its src attribute dropped.
//
// It reports whether the output differs from sanitizedHTML.
func rewriteSanitizedImages(sanitizedHTML string) (string, bool) {
	// bluemonday lowercases element tag names.
	// Skip tokenization when there is no <img tag present.
	if !strings.Contains(sanitizedHTML, "<img") {
		return sanitizedHTML, false
	}

	z := html.NewTokenizer(strings.NewReader(sanitizedHTML))
	var out strings.Builder
	outInitialized := false
	offset := 0

	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			break
		}

		rawLen := len(z.Raw())
		tokenEnd := offset + rawLen

		if tt != html.StartTagToken && tt != html.SelfClosingTagToken {
			if outInitialized {
				out.WriteString(sanitizedHTML[offset:tokenEnd])
			}
			offset = tokenEnd
			continue
		}

		tagName, hasAttr := z.TagName()
		if string(tagName) != "img" || !hasAttr {
			if outInitialized {
				out.WriteString(sanitizedHTML[offset:tokenEnd])
			}
			offset = tokenEnd
			continue
		}

		var attrsBuf [8]html.Attribute
		attrs := attrsBuf[:0]
		changed := false
		for hasAttr {
			k, v, more := z.TagAttr()
			hasAttr = more
			key := string(k)
			val := string(v)
			if key == "src" {
				rewritten, ok := rewriteImageURL(val)
				switch {
				case rewritten == aboutInvalidURL:
					changed = true
					continue
				case !ok:
					// Already a canonical proxy URL: keep verbatim.
				default:
					val = rewritten
					changed = true
				}
			}
			attrs = append(attrs, html.Attribute{Key: key, Val: val})
		}

		if !changed {
			if outInitialized {
				out.WriteString(sanitizedHTML[offset:tokenEnd])
			}
			offset = tokenEnd
			continue
		}

		if !outInitialized {
			out.Grow(len(sanitizedHTML) + 64)
			out.WriteString(sanitizedHTML[:offset])
			outInitialized = true
		}
		writeImgTag(&out, tt, attrs)
		offset = tokenEnd
	}

	if !outInitialized {
		return sanitizedHTML, false
	}
	if offset < len(sanitizedHTML) {
		out.WriteString(sanitizedHTML[offset:])
	}
	return out.String(), true
}

func writeImgTag(out *strings.Builder, tt html.TokenType, attrs []html.Attribute) {
	out.WriteString("<img")
	for _, a := range attrs {
		out.WriteByte(' ')
		out.WriteString(a.Key)
		out.WriteString(`="`)
		out.WriteString(html.EscapeString(a.Val))
		out.WriteByte('"')
	}
	if tt == html.SelfClosingTagToken {
		out.WriteString("/>")
	} else {
		out.WriteByte('>')
	}
}

func normalizeLineEndings(gmiContent string) []byte {
	i := strings.Index(gmiContent, "\r\n")
	if i < 0 {
		return []byte(gmiContent)
	}
	// Strip \r before \n in one pass/allocation since output is strictly shorter
	out := make([]byte, 0, len(gmiContent))
	s := gmiContent
	for {
		out = append(out, s[:i]...)
		out = append(out, '\n')
		s = s[i+2:]
		i = strings.Index(s, "\r\n")
		if i < 0 {
			return append(out, s...)
		}
	}
}

func preallocSize(inputLen int) int {
	if inputLen <= maxPrealloc/2 {
		return inputLen * 2
	}
	return maxPrealloc
}

// Convert renders Markdown to sanitized HTML. The wrap parameter is part of the
// syntax.Renderer interface and is only honored by the vanilla renderer.
func (b *BlackfridayRenderer) Convert(gmiContent string, _ bool) string {
	// sha256.Sum256 only reads its input slice, so viewing gmiContent without
	// copying avoids allocating the entire post just to compute the cache key.
	cacheKey := sha256.Sum256(unsafe.Slice(unsafe.StringData(gmiContent), len(gmiContent)))

	if cached, ok := rendererCache.Load(cacheKey); ok {
		entry := cached.(cacheEntry)
		if time.Since(entry.timestamp) < cacheTTL {
			return entry.data // Cache hit!
		}
	}

	inputBytes := normalizeLineEndings(gmiContent)
	params := blackfriday.HTMLRendererParameters{
		Flags: blackfriday.CommonHTMLFlags,
	}
	proxy := imageProxyRenderer{Renderer: blackfriday.NewHTMLRenderer(params)}

	parser := blackfriday.New(
		blackfriday.WithExtensions(blackfriday.CommonExtensions),
	)
	ast := parser.Parse(inputBytes)
	rendered := renderedBufferPool.Get().(*bytes.Buffer)
	rendered.Reset()
	rendered.Grow(preallocSize(len(inputBytes)))
	proxy.RenderHeader(rendered, ast)
	ast.Walk(func(node *blackfriday.Node, entering bool) blackfriday.WalkStatus {
		return proxy.RenderNode(rendered, node, entering)
	})
	proxy.RenderFooter(rendered, ast)

	var result string
	if len(bytes.TrimSpace(rendered.Bytes())) == 0 {
		result = rendered.String()
	} else {
		var sanitized strings.Builder
		sanitizedPrealloc := rendered.Len()
		if sanitizedPrealloc > maxPrealloc {
			sanitizedPrealloc = maxPrealloc
		}
		sanitized.Grow(sanitizedPrealloc)
		if err := ugcPolicy.SanitizeReaderToWriter(rendered, &sanitized); err == nil {
			var rewritten bool
			// HACK:
			// Stage 2 only needs to run when the source contains a literal
			// <img. That is safe because blackfriday emits <img> exclusively
			// from Image nodes (html.go, case Image), and stage 1 already
			// rewrote every one of those. If a future renderer or blackfriday
			// change emits <img> from anywhere else, this gate must go, or
			// unproxied sources will leak through silently.
			if hasRawImgTag(gmiContent) {
				result, rewritten = rewriteSanitizedImages(sanitized.String())
			} else {
				result = sanitized.String()
			}
			// Clone if bluemonday stripped most of a large input so the cached
			// string does not pin a huge slack backing array in rendererCache.
			if !rewritten && sanitized.Cap()-sanitized.Len() > 4096 && sanitized.Cap()/2 > sanitized.Len() {
				result = strings.Clone(result)
			}
		}
	}
	if rendered.Cap() <= maxPooledBuf {
		rendered.Reset()
		renderedBufferPool.Put(rendered)
	}

	rendererCache.Store(cacheKey, cacheEntry{
		data:      result,
		timestamp: time.Now(),
	})
	return result
}

func (b *BlackfridayRenderer) Name() string {
	return "blackfriday"
}
