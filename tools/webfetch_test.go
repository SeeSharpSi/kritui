package tools

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func fetchHTMLFixture(t *testing.T, body, options string) webFetchResponse {
	t.Helper()
	client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		response := webResponse(request, http.StatusOK, body)
		response.Header.Set("Content-Type", "text/html; charset=utf-8")
		return response, nil
	})}
	args := json.RawMessage(`{"url":"https://example.com/reviews/heaters"` + options + `}`)
	raw, err := (WebFetchTool{HTTPClient: client}).Execute(t.Context(), args)
	if err != nil {
		t.Fatal(err)
	}
	var result webFetchResponse
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestWebFetchArticle(t *testing.T) {
	body := `<title>Heater lab results</title><meta name="author" content="Jane Smith">
	<meta property="og:site_name" content="Lab News">
	<meta property="article:published_time" content="2026-01-03T12:00:00Z">
	<nav>` + strings.Repeat("Menu entry ", 900) + `</nav>
	<article><h1>Heater lab results</h1><div class="cookie-banner">Accept cookies</div>
	<p>Résumé: ` + strings.Repeat("We measured the temperature, power draw, and noise of each heater in the lab. ", 10) + `</p>
	<h2>Measurements</h2><ul><li>Quiet mode</li><li>High power</li></ul>
	<table><tr><th>Model</th><th>Noise</th></tr><tr><td>VH200</td><td>42 dB</td></tr></table>
	<p>See <a href="/methods">test methods</a>.</p>
	<div class="related-posts">Other stories</div></article><footer>Footer links</footer>`
	got := fetchHTMLFixture(t, body, "")
	if got.Title != "Heater lab results" || got.Author != "Jane Smith" || got.Site != "Lab News" || got.Published != "2026-01-03" {
		t.Errorf("unexpected article metadata: %+v", got)
	}
	for _, want := range []string{"Résumé", "## Measurements", "- Quiet mode", "| VH200 | 42 dB |", "https://example.com/methods"} {
		if !strings.Contains(got.Content, want) {
			t.Errorf("missing %q in %s", want, got.Content)
		}
	}
	for _, noise := range []string{"Menu entry", "Accept cookies", "Other stories", "Footer links"} {
		if strings.Contains(got.Content, noise) {
			t.Errorf("retained %q", noise)
		}
	}
	page := fetchHTMLFixture(t, body, `,"offset":4,"limit":15`)
	if page.Content != string([]rune(got.Content)[4:19]) || !page.Truncated || page.Total != len([]rune(got.Content)) || page.Author != got.Author {
		t.Errorf("incorrect article page: %+v", page)
	}
}

func TestWebFetchPreservesReferencePages(t *testing.T) {
	for _, test := range []struct{ body, want string }{
		{`<nav><a href="/api">API reference</a></nav>`, "API reference"},
		{`<article>First entry</article><article>Second entry</article>`, "Second entry"},
		{`<pre><code>go test ./...</code></pre>`, "go test ./..."},
		{`<table><tr><th>Name</th></tr><tr><td colspan="99999999">Heat</td></tr></table>`, "| Heat |"},
	} {
		if got := fetchHTMLFixture(t, test.body, ""); !strings.Contains(got.Content, test.want) {
			t.Errorf("want %q in %q", test.want, got.Content)
		}
	}
}

func TestWebFetchRequestAndRetryResults(t *testing.T) {
	for _, test := range []struct {
		name, result, wantError string
		challenge               bool
	}{
		{name: "initial error", result: "error", wantError: "webfetch: send request:"},
		{name: "retry error", result: "error", wantError: "webfetch: send retry:", challenge: true},
		{name: "initial timeout", result: "timeout", wantError: "webfetch: request timed out"},
		{name: "retry timeout", result: "timeout", wantError: "webfetch: request timed out", challenge: true},
		{name: "retry success", result: "success", challenge: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var userAgents []string
			client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
				userAgents = append(userAgents, request.Header.Get("User-Agent"))
				if test.challenge && len(userAgents) == 1 {
					return challengeResponse(request), nil
				}
				switch test.result {
				case "error":
					return nil, errors.New("failed")
				case "timeout":
					<-request.Context().Done()
					return nil, request.Context().Err()
				default:
					return webResponse(request, http.StatusOK, "retried content"), nil
				}
			})}

			arguments := json.RawMessage(`{"url":"https://example.com","timeout":0.001}`)
			result, err := (WebFetchTool{HTTPClient: client}).Execute(t.Context(), arguments)
			if test.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantError) {
					t.Fatalf("Execute() error = %v, want containing %q", err, test.wantError)
				}
			} else {
				var response webFetchResponse
				if err != nil || json.Unmarshal([]byte(result), &response) != nil || response.Content != "retried content" {
					t.Fatalf("Execute() = %q, %v, want retried content", result, err)
				}
			}
			wantCalls := 1
			if test.challenge {
				wantCalls = 2
			}
			if len(userAgents) != wantCalls || userAgents[0] != webFetchBrowserUserAgent || test.challenge && userAgents[1] != "opencode" {
				t.Errorf("User-Agent values = %q, want browser then optional opencode", userAgents)
			}
		})
	}
}

func TestWebFetchRejectsNonPublicDestinations(t *testing.T) {
	for _, address := range []string{
		"http://127.0.0.1",
		"http://10.0.0.1",
		"http://169.254.169.254",
		"http://192.168.1.1",
		"http://[::1]",
		"http://[fc00::1]",
		"http://[fe80::1]",
		"http://localhost",
	} {
		t.Run(address, func(t *testing.T) {
			_, err := (WebFetchTool{}).Execute(t.Context(), json.RawMessage(`{"url":`+strconvQuote(address)+`}`))
			if err == nil || !strings.Contains(err.Error(), "public IP address") {
				t.Fatalf("Execute() error = %v, want public IP address rejection", err)
			}
		})
	}
}

func TestWebFetchIPPolicyRejectsMappedAndReservedAddresses(t *testing.T) {
	for _, address := range []string{
		"::ffff:127.0.0.1",
		"100.64.0.1",
		"192.0.2.1",
		"198.18.0.1",
		"2001:db8::1",
		"2002:7f00:1::",
		"4000::1",
		"fec0::1",
	} {
		if isPublicWebFetchIP(netip.MustParseAddr(address)) {
			t.Errorf("isPublicWebFetchIP(%q) = true, want false", address)
		}
	}
	if !isPublicWebFetchIP(netip.MustParseAddr("2606:4700:4700::1111")) {
		t.Error("isPublicWebFetchIP(public IPv6) = false, want true")
	}
}

func TestWebFetchRejectsCredentialsAndAlternatePorts(t *testing.T) {
	for _, test := range []struct {
		address, want string
	}{
		{address: "https://user:secret@example.com", want: "credentials are not allowed"},
		{address: "http://example.com:8080", want: "default port"},
		{address: "https://example.com:8443", want: "default port"},
	} {
		t.Run(test.address, func(t *testing.T) {
			_, err := (WebFetchTool{}).Execute(t.Context(), json.RawMessage(`{"url":`+strconvQuote(test.address)+`}`))
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Execute() error = %v, want containing %q", err, test.want)
			}
		})
	}
}

func TestWebFetchValidatesEveryRedirect(t *testing.T) {
	var requested []string
	client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		requested = append(requested, request.URL.String())
		switch request.URL.Hostname() {
		case "example.com":
			return redirectResponse(request, "https://example.net/next"), nil
		case "example.net":
			return redirectResponse(request, "http://127.0.0.1/private"), nil
		default:
			return webResponse(request, http.StatusOK, "private"), nil
		}
	})}

	_, err := (WebFetchTool{HTTPClient: client}).Execute(t.Context(), json.RawMessage(`{"url":"https://example.com/start"}`))
	if err == nil || !strings.Contains(err.Error(), "public IP address") {
		t.Fatalf("Execute() error = %v, want redirect destination rejection", err)
	}
	if len(requested) != 2 {
		t.Fatalf("requested URLs = %q, want two public hops only", requested)
	}
}

func TestWebFetchAppliesURLPolicyToRedirects(t *testing.T) {
	for _, test := range []struct {
		name, location, want string
	}{
		{name: "credentials", location: "https://user:secret@example.net", want: "credentials are not allowed"},
		{name: "alternate port", location: "https://example.net:8443", want: "default port"},
		{name: "unsupported scheme", location: "ftp://example.net/file", want: "must start with http:// or https://"},
	} {
		t.Run(test.name, func(t *testing.T) {
			requests := 0
			client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
				requests++
				return redirectResponse(request, test.location), nil
			})}

			_, err := (WebFetchTool{HTTPClient: client}).Execute(t.Context(), json.RawMessage(`{"url":"https://example.com"}`))
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Execute() error = %v, want containing %q", err, test.want)
			}
			if requests != 1 {
				t.Errorf("request count = %d, want redirect blocked before second request", requests)
			}
		})
	}
}

func TestWebFetchAllowsPublicDestination(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		return webResponse(request, http.StatusOK, "public content"), nil
	})}

	result, err := (WebFetchTool{HTTPClient: client}).Execute(t.Context(), json.RawMessage(`{"url":"https://example.com"}`))
	if err != nil || !strings.Contains(result, "public content") {
		t.Fatalf("Execute() = %q, %v, want public content", result, err)
	}
}

func TestWebFetchDialerRejectsDNSResolvingToNonPublicAddress(t *testing.T) {
	dialCalled := false
	dialer := webFetchDialer{
		lookupNetIP: func(context.Context, string, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("93.184.216.34"), netip.MustParseAddr("10.0.0.1")}, nil
		},
		dialContext: func(context.Context, string, string) (net.Conn, error) {
			dialCalled = true
			return nil, errors.New("unexpected dial")
		},
	}

	_, err := dialer.DialContext(t.Context(), "tcp", "example.com:443")
	if err == nil || !strings.Contains(err.Error(), "non-public IP address") {
		t.Fatalf("DialContext() error = %v, want non-public address rejection", err)
	}
	if dialCalled {
		t.Fatal("DialContext() dialed before validating every resolved address")
	}
}

func TestWebFetchDialerDialsResolvedPublicAddress(t *testing.T) {
	wantErr := errors.New("dial stopped")
	var dialed string
	dialer := webFetchDialer{
		lookupNetIP: func(context.Context, string, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		},
		dialContext: func(_ context.Context, _, address string) (net.Conn, error) {
			dialed = address
			return nil, wantErr
		},
	}

	_, err := dialer.DialContext(t.Context(), "tcp", "example.com:443")
	if !errors.Is(err, wantErr) {
		t.Fatalf("DialContext() error = %v, want %v", err, wantErr)
	}
	if dialed != "93.184.216.34:443" {
		t.Errorf("dialed address = %q, want resolved public IP", dialed)
	}
}

func challengeResponse(request *http.Request) *http.Response {
	response := webResponse(request, http.StatusForbidden, "challenge")
	response.Header.Set("cf-mitigated", "challenge")
	return response
}

func redirectResponse(request *http.Request, location string) *http.Response {
	response := webResponse(request, http.StatusFound, "redirect")
	response.Header.Set("Location", location)
	return response
}

func strconvQuote(value string) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

func webResponse(request *http.Request, status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Status:     http.StatusText(status),
		Header:     http.Header{"Content-Type": {"text/plain"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    request,
	}
}
