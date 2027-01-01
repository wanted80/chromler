package browser

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/andybalholm/brotli"
	"github.com/chromedp/cdproto/extensions"
	"github.com/klauspost/compress/zstd"
	"github.com/wanted80/chromler/internal/model"
)

var tooLarge = errors.New("response exceeds 5 MiB")
var invalidEncoding = errors.New("invalid or incomplete compressed JSON response")

// Chrome's renderer may accept a complete JSON prefix from an incomplete gzip
// stream. Retain the encoded bytes so the worker can verify the entire stream.
const manifest = `{
 "manifest_version":3, "name":"Chromler JSON transfer", "version":"1",
 "permissions":["declarativeNetRequestWithHostAccess"],
 "host_permissions":["https://*/*","http://*/*"],
 "declarative_net_request":{"rule_resources":[{"id":"encoding","enabled":true,"path":"rules.json"}]}
}`

func (s *Session) installEncodingRules(ctx context.Context) (func(), error) {
	dir, err := os.MkdirTemp("", "chromler-json-")
	if err != nil {
		return nil, err
	}
	var rules []json.RawMessage
	for i, name := range []string{"gzip", "x-gzip", "deflate", "br", "zstd"} {
		rules = append(rules, json.RawMessage(fmt.Sprintf(`{"id":%d,"condition":{"resourceTypes":["main_frame"],"responseHeaders":[{"header":"content-encoding","values":[%q]}]},"action":{"type":"modifyHeaders","responseHeaders":[{"header":"content-encoding","operation":"set","value":"x-chromler-%s"}]}}`, i+1, name, name)))
	}
	b, err := json.Marshal(rules)
	if err == nil {
		err = os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(manifest), 0600)
	}
	if err == nil {
		err = os.WriteFile(filepath.Join(dir, "rules.json"), b, 0600)
	}
	var installed extensions.LoadUnpackedResult
	if err == nil {
		err = s.send(ctx, s.browser, "Extensions.loadUnpacked", extensions.LoadUnpackedParams{Path: dir, EnableInIncognito: new(true)}, &installed)
	}
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	return func() {
		closing, cancel := context.WithTimeout(s.ctx, ms(s.cfg.CloseTimeoutMs))
		defer cancel()
		if err := s.send(closing, s.browser, "Extensions.uninstall", extensions.UninstallParams{ID: installed.ID}, nil); err != nil {
			// A global extension surviving the job would change subsequent HTML crawls.
			_ = s.Close()
		}
		os.RemoveAll(dir)
	}, nil
}

// A size hint can save a full copy for large documents. Never use it as
// evidence of completion or as the limit. The decoder must reach EOF to
// check the trailer, and a gzip stream can contain multiple members.
func limitedRead(r io.Reader, hint int) ([]byte, error) {
	r = io.LimitReader(r, model.MaxDocumentBytes+1)
	var data []byte
	var err error
	if hint > 0 && hint <= model.MaxDocumentBytes {
		// ReadFrom needs MinRead bytes free to probe for EOF without growing.
		buf := bytes.NewBuffer(make([]byte, 0, hint+bytes.MinRead))
		_, err = buf.ReadFrom(r)
		data = buf.Bytes()
	} else {
		data, err = io.ReadAll(r)
	}
	if len(data) > model.MaxDocumentBytes {
		return nil, tooLarge
	}
	return data, err
}

func decodeJSON(data []byte, encoding string) ([]byte, error) {
	if len(data) > model.MaxDocumentBytes {
		return nil, tooLarge
	}
	b := bytes.NewReader(data)
	var reader io.ReadCloser
	var err error
	var hint int
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "", "identity":
		return data, nil
	case "x-chromler-gzip", "x-chromler-x-gzip":
		reader, err = gzip.NewReader(b)
		if err == nil {
			// ISIZE is the uncompressed length of the last member modulo 2^32.
			hint = int(binary.LittleEndian.Uint32(data[len(data)-4:]))
		}
	case "x-chromler-deflate":
		reader, err = zlib.NewReader(b)
	case "x-chromler-br":
		reader = io.NopCloser(brotli.NewReader(b))
	case "x-chromler-zstd":
		var decoder *zstd.Decoder
		decoder, err = zstd.NewReader(b, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(32<<20))
		if err == nil {
			reader = decoder.IOReadCloser()
		}
	default:
		return nil, invalidEncoding
	}
	if err != nil {
		return nil, invalidEncoding
	}
	defer reader.Close()
	decoded, err := limitedRead(reader, hint)
	if errors.Is(err, tooLarge) {
		return nil, tooLarge
	}
	if err != nil || b.Len() != 0 {
		return nil, invalidEncoding
	}
	return decoded, nil
}
