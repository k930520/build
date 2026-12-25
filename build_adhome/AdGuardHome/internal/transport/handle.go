package transport

import (
	"bytes"
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/AdguardTeam/golibs/logutil/slogutil"
)

func (t *Transport) HandleRequest(w http.ResponseWriter, r *http.Request) {
	logger := t.logger.With(slogutil.KeyPrefix, "handle")
	if regex := regexp.MustCompile(`^https://github\.com/([^/]+)/([^/]+)/(?:releases/(?:download/([^/]+)/|latest/download/)(.*)|archive/(.*))$`); r.Host == "github.com" && regex.MatchString(r.URL.String()) {
		http.Redirect(w, r, "https://gh-proxy.org/"+r.URL.String(), http.StatusFound)
		return
	}
	resp := &http.Response{}
	var err error
	if strings.Contains(r.RequestURI, "/service/api/v2/posts/") && strings.EqualFold(r.RequestURI, t.cache.key) {
		resp.StatusCode = http.StatusOK
		resp.Header = t.cache.header
		buf := bytes.NewReader(t.cache.body)
		resp.Body = io.NopCloser(buf)
	} else {
		resp, err = t.RoundTrip(r)
		if err != nil {
			resp, err = t.RoundTrip(r.Clone(r.Context()))
			if err != nil {
				logger.ErrorContext(r.Context(), "transport roundtrip is failed", slogutil.KeyError, err)
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
		if strings.Contains(r.RequestURI, "/service/api/v2/posts/") && resp.StatusCode == http.StatusOK {
			bodyBytes, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			t.cache.key = r.RequestURI
			t.cache.header = resp.Header
			t.cache.body = bodyBytes
			resp.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		}
	}
	defer func(Body io.ReadCloser) {
		_ = Body.Close()
	}(resp.Body)
	for key, values := range resp.Header {
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
	return
}
