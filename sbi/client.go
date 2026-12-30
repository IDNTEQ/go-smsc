package sbi

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// maxResponse bounds the body of an SBI response that is read.
const maxResponse = 1 << 20

// ClientOptions configure a Client.
type ClientOptions struct {
	// TLS is used for https:// peers; nil uses the system roots.
	TLS *tls.Config
	// Timeout of a request that sets none (default 10 s).
	Timeout time.Duration
	// DialTimeout of a new connection (default 3 s).
	DialTimeout time.Duration
}

// Client sends SBI requests over HTTP/2: with TLS (ALPN h2) to https:// URIs
// and with prior knowledge (h2c) to http:// URIs (TS 29.500 5.2, 5.3).
//
// Requests to a peer share connections, streamsPerConnection on each: the next
// connection is opened when the earlier ones carry that many. A peer that
// allows fewer streams makes the requests wait for one.
type Client struct {
	newHTTP func() *http.Client
	timeout time.Duration
	tokens  atomic.Pointer[TokenSource]

	mu    sync.Mutex
	conns []*http.Client   // each holds one connection per peer
	used  map[string][]int // requests in progress by scheme and host, per member of conns
}

// streamsPerConnection is the number of concurrent streams RFC 9113 6.5.2
// recommends every server to allow at least.
const streamsPerConnection = 100

// take returns the client for the next request to a peer: the first one with
// room on its connection. Call release when the request has ended.
func (c *Client) take(peer string) (hc *http.Client, release func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	used := c.used[peer]
	i := slices.IndexFunc(used, func(n int) bool { return n < streamsPerConnection })
	if i < 0 {
		i = len(used)
		used = append(used, 0)
		c.used[peer] = used
		if i == len(c.conns) {
			c.conns = append(c.conns, c.newHTTP())
		}
	}
	used[i]++
	return c.conns[i], func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.used[peer][i]--
	}
}

// NewClient returns a Client.
func NewClient(o ClientOptions) *Client {
	if o.Timeout <= 0 {
		o.Timeout = 10 * time.Second
	}
	if o.DialTimeout <= 0 {
		o.DialTimeout = 3 * time.Second
	}
	var p http.Protocols
	p.SetHTTP2(true)
	p.SetUnencryptedHTTP2(true)
	return &Client{timeout: o.Timeout, used: map[string][]int{}, newHTTP: func() *http.Client { return newHTTPClient(o, &p) }}
}

// newHTTPClient returns a client that keeps one connection to each peer.
func newHTTPClient(o ClientOptions, p *http.Protocols) *http.Client {
	tr := &http.Transport{
		Protocols: p,
		// One connection: requests at the same time wait for it instead of
		// opening one each, and past the peer's limit they wait for a stream.
		MaxConnsPerHost: 1,
		HTTP2: &http.HTTP2Config{StrictMaxConcurrentRequests: true,
			SendPingTimeout: time.Minute, PingTimeout: 15 * time.Second}, // a dead connection is noticed
		TLSClientConfig:     o.TLS,
		DialContext:         (&net.Dialer{Timeout: o.DialTimeout, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout: o.DialTimeout,
		IdleConnTimeout:     90 * time.Second,
		MaxIdleConnsPerHost: 1,
		ForceAttemptHTTP2:   true,
	}
	if tr.TLSClientConfig != nil {
		tr.TLSClientConfig = tr.TLSClientConfig.Clone()
	}
	return &http.Client{
		Transport: tr,
		// 307/308 from an SCP or an NF set are followed with the same
		// method and body (ES3XX, TS 29.500 6.10.9).
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return errors.New("more than 3 redirections")
			}
			if via[0].URL.Scheme == "https" && req.URL.Scheme != "https" {
				return errors.New("redirection from https to " + req.URL.Scheme + " refused")
			}
			return nil
		},
	}
}

// SetTokens makes the client request OAuth2 access tokens (TS 29.510 5.4.2.2)
// for requests with a Scope; nil turns it off.
func (c *Client) SetTokens(ts *TokenSource) { c.tokens.Store(ts) }

// CloseIdle closes idle connections.
func (c *Client) CloseIdle() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, hc := range c.conns {
		hc.CloseIdleConnections()
	}
}

// Request is one SBI request.
type Request struct {
	Op     string // operation name, for errors and logs
	Method string
	URL    string
	// Consumer identifies the sender: its NF type goes in User-Agent (TS
	// 29.500 5.2.2.2) and, with its instance id, into token requests.
	Consumer Consumer
	// TargetNFType and Scope of the access token; no token when Scope is "".
	TargetNFType string
	Scope        string
	ContentType  string
	Body         []byte
	Accept       string
	Header       http.Header
	Timeout      time.Duration // 0: the client's
}

// Consumer is the NF that sends a request.
type Consumer struct {
	NFType       string
	NFInstanceID string
}

// UserAgent is the User-Agent of the consumer: its NF type, then "-" and its
// instance id.
func (c Consumer) UserAgent() string {
	if c.NFInstanceID == "" {
		return c.NFType
	}
	return c.NFType + "-" + c.NFInstanceID
}

// Response is a 2xx answer.
type Response struct {
	Status int
	Header http.Header
	Body   []byte
}

// ContentType returns the media type of the response, without parameters.
func (r *Response) ContentType() string {
	mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return mt
}

// Do sends a request. A 2xx answer is returned; any other status is an
// *Error, a request without an answer a *TransportError.
func (c *Client) Do(ctx context.Context, r *Request) (*Response, error) {
	resp, err := c.do(ctx, r, false)
	if e := AsError(err); e != nil && e.Status == http.StatusUnauthorized && r.Scope != "" && c.tokens.Load() != nil {
		// The token may have been revoked or expired early: once more with a new one.
		resp, err = c.do(ctx, r, true)
	}
	return resp, err
}

func (c *Client) do(ctx context.Context, r *Request, fresh bool) (*Response, error) {
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = c.timeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// The token first: its request must not count as this one being sent.
	var bearer string
	if ts := c.tokens.Load(); ts != nil && r.Scope != "" {
		tok, err := ts.Token(ctx, r.Consumer, r.TargetNFType, r.Scope, fresh)
		if err != nil {
			return nil, &TransportError{Op: r.Op, Err: fmt.Errorf("access token: %w", err)}
		}
		bearer = tok
	}
	var sent atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteHeaders: func() { sent.Store(true) },
		WroteRequest: func(httptrace.WroteRequestInfo) { sent.Store(true) },
	})
	var body io.Reader
	if r.Body != nil {
		body = bytes.NewReader(r.Body)
	}
	req, err := http.NewRequestWithContext(ctx, r.Method, r.URL, body)
	if err != nil {
		return nil, &TransportError{Op: r.Op, Err: err}
	}
	for k, v := range r.Header {
		req.Header[k] = v
	}
	if r.ContentType != "" {
		req.Header.Set("Content-Type", r.ContentType)
	}
	accept := r.Accept
	if accept == "" {
		accept = ContentTypeJSON + ", " + ContentTypeProblem
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", r.Consumer.UserAgent())
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	hc, release := c.take(req.URL.Scheme + "://" + req.URL.Host)
	defer release()
	hr, err := hc.Do(req)
	if err != nil {
		return nil, &TransportError{Op: r.Op, Sent: sent.Load(), Err: err}
	}
	defer func() { _ = hr.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(hr.Body, maxResponse+1))
	if err != nil {
		return nil, &TransportError{Op: r.Op, Sent: true, Err: err}
	}
	if len(b) > maxResponse {
		return nil, &TransportError{Op: r.Op, Sent: true, Err: errors.New("response body too long")}
	}
	if hr.StatusCode < 200 || hr.StatusCode > 299 {
		e := &Error{Op: r.Op, Status: hr.StatusCode}
		if mt, _, _ := mime.ParseMediaType(hr.Header.Get("Content-Type")); (mt == ContentTypeProblem || mt == ContentTypeJSON) && len(b) > 0 {
			var pd ProblemDetails
			if json.Unmarshal(b, &pd) == nil {
				e.Problem = &pd
			}
		}
		if ra, err := strconv.Atoi(strings.TrimSpace(hr.Header.Get("Retry-After"))); err == nil && ra > 0 {
			e.RetryAfter = ra
		}
		return nil, e
	}
	return &Response{Status: hr.StatusCode, Header: hr.Header, Body: b}, nil
}

// JSON sends in (if not nil) as JSON and decodes a JSON answer into out (if
// not nil).
func (c *Client) JSON(ctx context.Context, r *Request, in, out any) (*Response, error) {
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		r.Body = b
		if r.ContentType == "" {
			r.ContentType = ContentTypeJSON
		}
	}
	resp, err := c.Do(ctx, r)
	if err != nil {
		return nil, err
	}
	if out != nil && len(resp.Body) > 0 {
		if err := json.Unmarshal(resp.Body, out); err != nil {
			return resp, &TransportError{Op: r.Op, Sent: true, Err: fmt.Errorf("answer does not decode: %w", err)}
		}
	}
	return resp, nil
}

// TokenSource gets OAuth2 access tokens from the NRF with the client
// credentials grant (TS 29.510 5.4.2.2, 6.3.5.2.2) and keeps them until
// shortly before they expire.
type TokenSource struct {
	nrf    func() string // NRF apiRoot
	client *Client

	// OnError is called when the NRF gave no token (nil: not).
	OnError func(error)

	mu     sync.Mutex
	tokens map[string]token
}

type token struct {
	value   string
	expires time.Time
}

// NewTokenSource returns a token source that asks the NRF at the apiRoot
// nrf returns. client sends the token requests (without a token).
func NewTokenSource(nrf func() string, client *Client) *TokenSource {
	return &TokenSource{nrf: nrf, client: client, tokens: map[string]token{}}
}

// AccessTokenRsp is the NRF's answer to an access token request.
type AccessTokenRsp struct {
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"`
	ExpiresIn   int    `json:"expires_in,omitempty"`
	Scope       string `json:"scope,omitempty"`
}

// Token returns a token for scope towards targetNFType; fresh skips the cache.
func (ts *TokenSource) Token(ctx context.Context, c Consumer, targetNFType, scope string, fresh bool) (string, error) {
	key := c.NFType + "|" + targetNFType + "|" + scope
	ts.mu.Lock()
	t, ok := ts.tokens[key]
	ts.mu.Unlock()
	if ok && !fresh && time.Now().Before(t.expires) {
		return t.value, nil
	}
	form := url.Values{
		"grant_type":   {"client_credentials"},
		"nfInstanceId": {c.NFInstanceID},
		"nfType":       {c.NFType},
		"scope":        {scope},
	}
	if targetNFType != "" {
		form.Set("targetNfType", targetNFType)
	}
	var rsp AccessTokenRsp
	_, err := ts.client.JSON(ctx, &Request{
		Op:          "Nnrf_AccessToken_Get",
		Method:      http.MethodPost,
		URL:         strings.TrimSuffix(ts.nrf(), "/") + "/oauth2/token",
		Consumer:    c,
		ContentType: "application/x-www-form-urlencoded",
		Body:        []byte(form.Encode()),
	}, nil, &rsp)
	if err != nil {
		if ts.OnError != nil {
			ts.OnError(err)
		}
		return "", err
	}
	if rsp.AccessToken == "" || !strings.EqualFold(rsp.TokenType, "bearer") {
		return "", errors.New("the NRF returned no bearer token")
	}
	life := time.Duration(rsp.ExpiresIn) * time.Second
	if life <= 0 {
		life = 5 * time.Minute
	}
	ts.mu.Lock()
	ts.tokens[key] = token{value: rsp.AccessToken, expires: time.Now().Add(life - min(30*time.Second, life/10))}
	ts.mu.Unlock()
	return rsp.AccessToken, nil
}
