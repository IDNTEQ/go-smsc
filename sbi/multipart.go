package sbi

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/textproto"
	"strings"
)

// Media types of the SMS operations (TS 29.540 6.1.2.2.2, TS 29.500 5.4).
const (
	ContentTypeJSON     = "application/json"
	ContentTypeProblem  = "application/problem+json"
	ContentTypePatch    = "application/json-patch+json"
	ContentTypeSMS      = "application/vnd.3gpp.sms"
	ContentTypeMultipar = "multipart/related"
)

// SMSContentID is the Content-ID go-smsc gives the binary part it sends.
const SMSContentID = "sms"

// RefToBinaryData points from the JSON part to a binary part by its
// Content-ID (TS 29.571 5.4.4.43).
type RefToBinaryData struct {
	ContentID string `json:"contentId"`
}

// ErrMultipart marks a body that is not the expected multipart/related.
var ErrMultipart = errors.New("malformed multipart body")

// maxPart bounds each part of a multipart body that is read.
const maxPart = 64 << 10

// EncodeMultipart builds a multipart/related body (TS 29.500 6.1.2.4 style,
// RFC 2387): the JSON root part first, then one binary part of media type
// binType with Content-ID cid. It returns the Content-Type header value.
func EncodeMultipart(jsonPart []byte, binType, cid string, bin []byte) (contentType string, body []byte, err error) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", nil, err
	}
	if err := w.SetBoundary("gosmsc-" + hex.EncodeToString(b[:])); err != nil {
		return "", nil, err
	}
	h := textproto.MIMEHeader{}
	h.Set("Content-Type", ContentTypeJSON)
	p, err := w.CreatePart(h)
	if err != nil {
		return "", nil, err
	}
	if _, err := p.Write(jsonPart); err != nil {
		return "", nil, err
	}
	h = textproto.MIMEHeader{}
	h.Set("Content-Type", binType)
	h.Set("Content-Id", cid)
	if p, err = w.CreatePart(h); err != nil {
		return "", nil, err
	}
	if _, err := p.Write(bin); err != nil {
		return "", nil, err
	}
	if err := w.Close(); err != nil {
		return "", nil, err
	}
	ct := mime.FormatMediaType(ContentTypeMultipar, map[string]string{"boundary": w.Boundary(), "type": ContentTypeJSON})
	return ct, buf.Bytes(), nil
}

// Multipart is a parsed body: the JSON root part and the binary parts by
// Content-ID (without angle brackets).
type Multipart struct {
	JSON   []byte
	Binary map[string]BinaryPart
}

// BinaryPart is a non-JSON part of a multipart body.
type BinaryPart struct {
	ContentType string
	Data        []byte
}

// Part returns the binary part a RefToBinaryData names.
func (m *Multipart) Part(ref *RefToBinaryData) (BinaryPart, bool) {
	if ref == nil || m == nil {
		return BinaryPart{}, false
	}
	p, ok := m.Binary[normCID(ref.ContentID)]
	return p, ok
}

// normCID strips the angle brackets RFC 2392 puts around a Content-ID and a
// "cid:" prefix of a reference to one.
func normCID(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "cid:")
	return strings.TrimSuffix(strings.TrimPrefix(s, "<"), ">")
}

// ParseMultipart reads a multipart/related body. The root part is the first
// part, unless the "start" parameter names another (RFC 2387). A plain
// application/json body (no binary part) is accepted as well.
func ParseMultipart(contentType string, body []byte) (*Multipart, error) {
	mt, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return nil, fmt.Errorf("%w: content type %q: %v", ErrMultipart, contentType, err)
	}
	if mt == ContentTypeJSON {
		return &Multipart{JSON: body, Binary: map[string]BinaryPart{}}, nil
	}
	if mt != ContentTypeMultipar {
		return nil, fmt.Errorf("%w: content type %q", ErrMultipart, mt)
	}
	boundary := params["boundary"]
	if boundary == "" {
		return nil, fmt.Errorf("%w: no boundary", ErrMultipart)
	}
	start := normCID(params["start"])
	r := multipart.NewReader(bytes.NewReader(body), boundary)
	out := &Multipart{Binary: map[string]BinaryPart{}}
	type part struct {
		ct, cid string
		data    []byte
	}
	var parts []part
	for {
		p, err := r.NextRawPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrMultipart, err)
		}
		data, err := io.ReadAll(io.LimitReader(p, maxPart+1))
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrMultipart, err)
		}
		if len(data) > maxPart {
			return nil, fmt.Errorf("%w: part longer than %d octets", ErrMultipart, maxPart)
		}
		ct := p.Header.Get("Content-Type")
		if ct == "" {
			ct = "text/plain" // RFC 2046 default
		}
		parts = append(parts, part{ct: ct, cid: normCID(p.Header.Get("Content-Id")), data: data})
		if len(parts) > 8 {
			return nil, fmt.Errorf("%w: too many parts", ErrMultipart)
		}
	}
	if len(parts) == 0 {
		return nil, fmt.Errorf("%w: no parts", ErrMultipart)
	}
	root := 0
	if start != "" {
		root = -1
		for i, p := range parts {
			if p.cid == start {
				root = i
			}
		}
		if root < 0 {
			return nil, fmt.Errorf("%w: no part with the start Content-ID %q", ErrMultipart, start)
		}
	}
	if rt, _, _ := mime.ParseMediaType(parts[root].ct); rt != ContentTypeJSON {
		return nil, fmt.Errorf("%w: root part is %q, not JSON", ErrMultipart, parts[root].ct)
	}
	out.JSON = parts[root].data
	for i, p := range parts {
		if i == root {
			continue
		}
		bt, _, _ := mime.ParseMediaType(p.ct)
		out.Binary[p.cid] = BinaryPart{ContentType: bt, Data: p.data}
	}
	return out, nil
}
