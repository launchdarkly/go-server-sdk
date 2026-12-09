package ldntlm

import (
	"bytes"
	"crypto/hmac"
	"crypto/md5"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/launchdarkly/go-test-helpers/v3/httphelpers"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/launchdarkly/go-server-sdk/v7/ldhttp"
)

const (
	username      = "username"
	password      = "password"
	domain        = "domain"
	targetURL     = "http://example.com/test"
	targetServer  = "example.com:80"
	targetURLPath = "/test"
	responseBody  = "hello"
	// NT hash (MD4 of the UTF-16LE password) of password, used to verify the client's NTLMv2 response.
	passwordNTHash = "8846f7eaee8fb117ad06bdd830b7586c"
	// A CHALLENGE message captured from a server whose domain is TESTNT. Bytes 24-31 are the
	// server challenge.
	proxyAuthStep2Challenge = "NTLM TlRMTVNTUAACAAAADAAMADAAAAA1gomgZ38cVXpe6WwAAAAAAAAAAEYARgA8AAAAVABFAFMAVABOAFQAAgAMAFQARQBTAFQATgBUAAEADABNAEUATQBCAEUAUgADAB4AbQBlAG0AYgBlAHIALgB0AGUAcwB0AC4AYwBvAG0AAAAAAA=="
)

func TestCanConnectToNTLMProxyServer(t *testing.T) {
	httphelpers.WithServer(makeFakeNTLMProxyHandler(), func(server *httptest.Server) {
		factory, err := NewNTLMProxyHTTPClientFactory(server.URL, username, password, domain)
		require.NoError(t, err)
		client := factory()

		resp, err := client.Get(targetURL)
		require.NoError(t, err)
		assert.Equal(t, 200, resp.StatusCode)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.Equal(t, responseBody, string(body))
	})
}

func TestCanConnectSecurelyToNTLMProxyServerWithSelfSignedCert(t *testing.T) {
	handler := makeFakeNTLMProxyHandler()
	httphelpers.WithSelfSignedServer(handler, func(server *httptest.Server, certData []byte, certs *x509.CertPool) {
		factory, err := NewNTLMProxyHTTPClientFactory(server.URL, username, password, domain,
			ldhttp.CACertOption(certData))
		require.NoError(t, err)
		client := factory()

		resp, err := client.Get(targetURL)
		require.NoError(t, err)
		assert.Equal(t, 200, resp.StatusCode)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.Equal(t, responseBody, string(body))
	})
}

func TestInvalidParameters(t *testing.T) {
	_, err := NewNTLMProxyHTTPClientFactory("", "user", "pass", domain)
	assert.Error(t, err)

	_, err = NewNTLMProxyHTTPClientFactory("http://proxy", "", "pass", domain)
	assert.Error(t, err)

	_, err = NewNTLMProxyHTTPClientFactory("http://proxy", "user", "", domain)
	assert.Error(t, err)

	_, err = NewNTLMProxyHTTPClientFactory("://bad", "user", "pass", domain)
	assert.Error(t, err)

	_, err = NewNTLMProxyHTTPClientFactory("http://proxy", "user", "pass", "domain",
		ldhttp.CACertOption([]byte("not a valid cert")))
	assert.Error(t, err)
}

func makeFakeNTLMProxyHandler() http.Handler {
	// This is an extremely minimal simulation of an NTLM proxy exchange:
	// 1. Client sends CONNECT request, with Proxy-Authorization header containing "negotiate" message.
	//    Server sends 407 response, with Proxy-Authenticate header containing "challenge" message.
	// 2. Client sends CONNECT request, with Proxy-Authorization header containing "authorization" message.
	//    Server sends 200 response.
	// 3. Client sends GET request for target URL.
	//
	// NTLM authentication is connection-oriented: steps 2 and 3 must happen on the same connection
	// that received the 407 in step 1. As of Go 1.27.2, net/http.Server closes the connection after
	// responding to a CONNECT request (even a rejection), so the handler hijacks the connection on
	// the first request and speaks raw HTTP/1.1 for the rest of the exchange, as a real NTLM proxy
	// would.
	return http.HandlerFunc(func(w http.ResponseWriter, firstReq *http.Request) {
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			fmt.Println("ResponseWriter does not support hijacking")
			w.WriteHeader(500)
			return
		}
		conn, rw, err := hijacker.Hijack()
		if err != nil {
			fmt.Printf("Hijack failed: %s\n", err)
			return
		}
		defer conn.Close()

		send := func(rawResponse string) bool {
			_, err := rw.WriteString(rawResponse)
			if err == nil {
				err = rw.Flush()
			}
			if err != nil {
				fmt.Printf("Error writing response: %s\n", err)
			}
			return err == nil
		}

		req := firstReq
		for step := 1; step <= 3; step++ {
			if step > 1 {
				req, err = http.ReadRequest(rw.Reader)
				if err != nil {
					fmt.Printf("Error reading request for step %d: %s\n", step, err)
					return
				}
			}
			expectedMethod := "CONNECT"
			expectedURL := targetServer
			if step == 3 {
				expectedMethod = "GET"
				expectedURL = targetURLPath
			}
			if req.Method != expectedMethod {
				fmt.Printf("Expected %s, got %s for step %d\n", expectedMethod, req.Method, step)
				send("HTTP/1.1 405 Method Not Allowed\r\nContent-Length: 0\r\n\r\n")
				return
			}
			if req.RequestURI != expectedURL {
				fmt.Printf("Expected %s, got %s for step %d\n", expectedURL, req.RequestURI, step)
				send("HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\n\r\n")
				return
			}
			proxyAuth := req.Header.Get("Proxy-Authorization")
			badAuth := func() {
				fmt.Printf("Unexpected Proxy-Authorization value: %s\n", proxyAuth)
				send("HTTP/1.1 401 Unauthorized\r\nContent-Length: 0\r\n\r\n")
			}
			switch step {
			case 1:
				if _, err := ntlmMessage(proxyAuth, 1); err != nil {
					badAuth()
					return
				}
				if !send("HTTP/1.1 407 Proxy Authentication Required\r\nProxy-Authenticate: " +
					proxyAuthStep2Challenge + "\r\nContent-Length: 0\r\n\r\n") {
					return
				}
			case 2:
				if err := verifyAuthenticateMessage(proxyAuth); err != nil {
					fmt.Printf("AUTHENTICATE message rejected: %s\n", err)
					badAuth()
					return
				}
				// A 2xx response to CONNECT must not carry body-framing headers (RFC 9112 section
				// 6.3); after it, the connection is a tunnel to the target.
				if !send("HTTP/1.1 200 Connection established\r\n\r\n") {
					return
				}
			case 3:
				send(fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(responseBody), responseBody))
			}
		}
	})
}

// ntlmMessage decodes an "NTLM <base64>" header value and checks it is an NTLM message of the
// given type.
func ntlmMessage(header string, messageType uint32) ([]byte, error) {
	token, ok := strings.CutPrefix(header, "NTLM ")
	if !ok {
		return nil, errors.New("not an NTLM header")
	}
	msg, err := base64.StdEncoding.DecodeString(token)
	if err != nil {
		return nil, err
	}
	if len(msg) < 12 || !bytes.Equal(msg[:8], []byte("NTLMSSP\x00")) {
		return nil, errors.New("missing NTLMSSP signature")
	}
	if got := binary.LittleEndian.Uint32(msg[8:12]); got != messageType {
		return nil, fmt.Errorf("message type %d, want %d", got, messageType)
	}
	return msg, nil
}

// verifyAuthenticateMessage checks an AUTHENTICATE message (MS-NLMP 2.2.1.3) names the expected
// user and domain, and that its NTLMv2 response was computed from the expected password and the
// server challenge in proxyAuthStep2Challenge, as a server would (MS-NLMP 3.3.2).
func verifyAuthenticateMessage(header string) error {
	msg, err := ntlmMessage(header, 3)
	if err != nil {
		return err
	}
	field := func(offset int) ([]byte, error) {
		if len(msg) < offset+8 {
			return nil, errors.New("message too short")
		}
		n := int(binary.LittleEndian.Uint16(msg[offset:]))
		start := int(binary.LittleEndian.Uint32(msg[offset+4:]))
		if start+n > len(msg) {
			return nil, errors.New("field extends beyond message")
		}
		return msg[start : start+n], nil
	}
	nt, err := field(20)
	if err != nil {
		return err
	}
	rawDomain, err := field(28)
	if err != nil {
		return err
	}
	rawUser, err := field(36)
	if err != nil {
		return err
	}
	gotDomain, gotUser := fromUTF16LE(rawDomain), fromUTF16LE(rawUser)
	if gotUser != username || gotDomain != domain {
		return fmt.Errorf(`message names %s\%s, want %s\%s`, gotDomain, gotUser, domain, username)
	}
	if len(nt) < 16 {
		return errors.New("NTLMv2 response too short")
	}

	challenge, err := ntlmMessage(proxyAuthStep2Challenge, 2)
	if err != nil {
		return err
	}
	ntHash, _ := hex.DecodeString(passwordNTHash)
	responseKey := hmacMD5(ntHash, toUTF16LE(strings.ToUpper(gotUser)+gotDomain))
	if !hmac.Equal(hmacMD5(responseKey, challenge[24:32], nt[16:]), nt[:16]) {
		return errors.New("NTLMv2 response does not match the password")
	}
	return nil
}

func hmacMD5(key []byte, data ...[]byte) []byte {
	m := hmac.New(md5.New, key)
	for _, d := range data {
		m.Write(d)
	}
	return m.Sum(nil)
}

func toUTF16LE(s string) []byte {
	var b []byte
	for _, u := range utf16.Encode([]rune(s)) {
		b = binary.LittleEndian.AppendUint16(b, u)
	}
	return b
}

func fromUTF16LE(b []byte) string {
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = binary.LittleEndian.Uint16(b[2*i:])
	}
	return string(utf16.Decode(u))
}
