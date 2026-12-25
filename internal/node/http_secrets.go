package node

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/koltyakov/control/internal/secrets"
)

const maxRedirects = 10

// headerSecret is one headerSecrets entry of http.request or http.download.
type headerSecret struct {
	Secret string `json:"secret"`
	Prefix string `json:"prefix"`
}

// applyHeaders sets a request's literal headers. Go ignores Host among them and
// sends req.Host, so a literal Host goes there. Use policies check the URL's
// host only, so another Host would let a permitted secret reach a virtual host
// that its policy does not name; secret-bearing requests cannot change it.
func applyHeaders(req *http.Request, headers map[string]string, refs map[string]headerSecret) error {
	for k := range refs {
		if http.CanonicalHeaderKey(k) == "Host" {
			return errors.New("the Host header cannot use a secret reference")
		}
	}
	seen := false
	for k, v := range headers {
		if http.CanonicalHeaderKey(k) != "Host" {
			req.Header.Set(k, v)
			continue
		}
		if seen {
			return errors.New("the Host header was given more than once")
		}
		seen = true
		// Go would send an empty Host in place of one it considers invalid,
		// which includes three characters that a URL host may contain.
		if u, err := url.Parse("//" + v); err != nil || u.Host != v || u.Hostname() == "" || strings.ContainsAny(v, `<>"`) {
			return errors.New("the Host header must be a host name or address with an optional port")
		}
		if len(refs) == 0 {
			req.Host = v
		} else if !strings.EqualFold(v, req.URL.Host) {
			return errors.New("a Host header that differs from the URL host cannot be combined with headerSecrets")
		}
	}
	return nil
}

// followRedirect admits a redirect of a request without secrets. Go keeps a
// replaced Host for every Location without a scheme, including //other/path,
// which names another server.
func followRedirect(next *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	if next.URL.Scheme != "http" && next.URL.Scheme != "https" {
		return errors.New("redirect URL must use http or https")
	}
	if !strings.EqualFold(next.URL.Host, via[len(via)-1].URL.Host) {
		next.Host = ""
	}
	return nil
}

// applyHeaderSecrets checks every reference against its use policy for the URL
// the client will connect to, then sets the headers. A refused or conflicting
// reference sets no header, so the caller sends nothing. Secret-bearing
// requests must not follow redirects: the policy covers req.URL only.
func applyHeaderSecrets(req *http.Request, resolver *secrets.Resolver, refs map[string]headerSecret) error {
	list := make([]secrets.Reference, 0, len(refs))
	for k, ref := range refs {
		if req.Header.Values(k) != nil {
			return errors.New("header cannot have both a literal value and a secret reference")
		}
		list = append(list, secrets.Reference{Name: ref.Secret, Use: secrets.UseHTTP, URL: req.URL})
	}
	values, err := resolver.Resolve(list)
	if err != nil {
		return err
	}
	for k, ref := range refs {
		req.Header.Set(k, ref.Prefix+values[ref.Secret])
	}
	return nil
}
