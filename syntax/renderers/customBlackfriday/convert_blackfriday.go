// Package customBlackfriday is a customized version of the Blackfriday Markdown renderer
// that adds support for the vpub image proxy service.
//
// To use the vpub image proxy service, you only need to replace the URL of an image.
// For example, a URL such as "https://i.imgur.com/404" will be replaced with
// "http://localhost:1337/image-proxy?url=https://i.imgur.com/404"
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
)

const cacheTTL = 5 * time.Minute
const cleanupInterval = 1 * time.Minute

var ugcPolicy = bluemonday.UGCPolicy()
var rendererCache sync.Map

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
		originalURL := string(node.Destination)
		escapedURL := url.QueryEscape(originalURL)
		dst := make([]byte, 0, len(syntax.ImageProxyURLBase)+len(escapedURL))
		dst = append(dst, syntax.ImageProxyURLBase...)
		node.Destination = append(dst, escapedURL...)
	}
	return r.Renderer.RenderNode(w, node, entering)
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

func (b *BlackfridayRenderer) Convert(gmiContent string, wrap bool) string {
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
	base := blackfriday.NewHTMLRenderer(params)
	proxy := imageProxyRenderer{Renderer: base}

	// Parse does not use parser.renderer, so we avoid passing a boxed proxy to
	// New and keep proxy on the stack.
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
			result = sanitized.String()
			// Clone if bluemonday stripped most of a large input so the cached
			// string does not pin a huge slack backing array in rendererCache.
			if sanitized.Cap()-sanitized.Len() > 4096 && sanitized.Cap()/2 > sanitized.Len() {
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
