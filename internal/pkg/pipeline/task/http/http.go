package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/patterninc/caterpillar/internal/pkg/config"
	"github.com/patterninc/caterpillar/internal/pkg/duration"
	"github.com/patterninc/caterpillar/internal/pkg/pipeline/ack"
	"github.com/patterninc/caterpillar/internal/pkg/pipeline/record"
	"github.com/patterninc/caterpillar/internal/pkg/pipeline/task"
	"github.com/patterninc/caterpillar/internal/pkg/pipeline/task/http/status"
)

const defaultMaxConnsPerHost = 100

const (
	defaultOAuthVersion     = `1.0`
	defaultSignatureMethod  = `HMAC-SHA256`
	defaultExpectedStatuses = `200`
	defaultMethod           = http.MethodGet
	defaultTimeout          = duration.Duration(90 * time.Second)
	headerContextPrefix     = "http-header-%s"
)

var (
	ctx = context.Background()
)

type httpCore struct {
	task.Base        `yaml:",inline" json:",inline"`
	Method           string            `yaml:"method,omitempty" json:"method,omitempty"`
	Endpoint         string            `yaml:"endpoint,omitempty" json:"endpoint,omitempty"`
	Headers          map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
	ExpectedStatuses *status.Statuses  `yaml:"expected_statuses,omitempty" json:"expected_statuses,omitempty"`
	Body             string            `yaml:"body,omitempty" json:"body,omitempty"`
	NextPage         *config.String    `yaml:"next_page,omitempty" json:"next_page,omitempty"`
	Oauth            *oauth            `yaml:"oauth,omitempty" json:"oauth,omitempty"`
	Auth             *auth             `yaml:"auth,omitempty" json:"auth,omitempty"`
	Proxy            *proxy            `yaml:"proxy,omitempty" json:"proxy,omitempty"`
	Timeout          duration.Duration `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	MaxRetries       int               `yaml:"max_retries,omitempty" json:"max_retries,omitempty"`
	RetryDelay       duration.Duration `yaml:"retry_delay,omitempty" json:"retry_delay,omitempty"`
	MaxBackoff       duration.Duration `yaml:"max_backoff,omitempty" json:"max_backoff,omitempty"`
	IgnoreError      bool              `yaml:"ignore_error,omitempty" json:"ignore_error,omitempty"`
	client           *http.Client
	clientOnce       sync.Once
}

type result struct {
	Data    string              `json:"data"`
	Headers map[string][]string `json:"headers"`
}

func New() (task.Task, error) {

	expectedStatuses, err := status.New(defaultExpectedStatuses)
	if err != nil {
		return nil, err
	}

	return &httpCore{
		Method:           defaultMethod,
		ExpectedStatuses: expectedStatuses,
		MaxRetries:       defaultMaxRetries,
		RetryDelay:       defaultDelay,
		Timeout:          defaultTimeout,
	}, nil

}

func (h *httpCore) getClient() *http.Client {
	h.clientOnce.Do(func() {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.MaxConnsPerHost = defaultMaxConnsPerHost
		transport.MaxIdleConnsPerHost = defaultMaxConnsPerHost
		jar, _ := cookiejar.New(nil)
		h.client = &http.Client{
			Timeout:       time.Duration(h.Timeout),
			Transport:     transport,
			Jar:           jar,
			CheckRedirect: dropAuthHeaderOnHostChange,
		}
	})
	return h.client
}

// dropAuthHeaderOnHostChange removes the auth header when a redirect changes scheme, host, or port.
// The name is the one applyAuth stored on the request.
func dropAuthHeaderOnHostChange(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if len(via) == 0 || sameEndpoint(req.URL, via[0].URL) {
		return nil
	}
	name, _ := req.Context().Value(authHeaderContextKey{}).(string)
	if name != `` {
		req.Header.Del(name)
	}
	return nil
}

func (h *httpCore) newFromInput(data []byte) (*httpCore, error) {

	newHttp := &httpCore{
		Base: task.Base{
			Name:    h.Name,
			Type:    h.Type,
			Context: h.Context,
		},
		Method:           h.Method,
		Endpoint:         h.Endpoint,
		ExpectedStatuses: h.ExpectedStatuses,
		Body:             h.Body,
		NextPage:         h.NextPage,
		Oauth:            h.Oauth.copy(),
		Proxy:            h.Proxy,
		Timeout:          h.Timeout,
		MaxRetries:       h.MaxRetries,
		RetryDelay:       h.RetryDelay,
		MaxBackoff:       h.MaxBackoff,
		IgnoreError:      h.IgnoreError,
	}

	if err := json.Unmarshal(data, newHttp); err != nil {
		return nil, fmt.Errorf("cannot parse http payload: %w", err)
	}

	// Unmarshal must not see the shared pointer: encoding/json writes into a non-nil auth.
	newHttp.Auth = h.Auth
	if err := newHttp.rejectCombinedAuth(); err != nil {
		return nil, err
	}

	// we only append headers that are present in the current task (h) and missing in the new one
	if len(h.Headers) > 0 {
		if newHttp.Headers == nil {
			newHttp.Headers = make(map[string]string)
		}
		for k, v := range h.Headers {
			if _, found := newHttp.Headers[k]; !found {
				newHttp.Headers[k] = v
			}
		}
	}

	return newHttp, nil

}

func cleanURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	u.User = nil
	return u.String()
}

func (h *httpCore) Run(input <-chan *record.Record, output chan<- *record.Record) (err error) {

	// Task configuration, not a per-record failure.
	if err := h.rejectCombinedAuth(); err != nil {
		return err
	}

	// if we have input, treat each value as a URL and try to get data from it...
	if input != nil {
		for {
			rc, ok := h.GetRecord(input)
			if !ok {
				break
			}

			// let's get our http object
			newHttp, err := h.newFromInput(rc.Data)
			if err != nil {
				if errors.Is(err, errAuthAndOAuth) {
					return ack.Rejected(rc.Context, err)
				}
				if h.IgnoreError {
					fmt.Printf("WARN: %s: skipping record %d: %s\n", h.GetName(), rc.ID, err)
					ack.Release(rc.Context)
					continue
				}
				return ack.Rejected(rc.Context, err)
			}
			if err := newHttp.processItem(rc, output); err != nil {
				if newHttp.IgnoreError {
					ack.Release(rc.Context)
					continue
				}
				return ack.Rejected(rc.Context, err)
			}

			// one release per input record, however many pages it produced: each
			// page's send registered its own branch.
			ack.Release(rc.Context)
		}
	}

	// now we'll process the task configured item itself...
	if err := h.processItem(nil, output); err != nil {
		if h.IgnoreError {
			return nil
		}
		return err
	}
	return nil

}

func (h *httpCore) processItem(rc *record.Record, output chan<- *record.Record) error {

	// let's set the endpoint from which we start
	endpoint := h.Endpoint

	// if we do not have the endpoint, bail
	if endpoint == `` {
		return nil
	}

	// create a default record context if none provided
	if rc == nil {
		rc = &record.Record{Context: context.Background()}
	}

	handleErr := func(err error, failedEndpoint string) error {
		if h.IgnoreError {
			fmt.Printf("WARN: %s: skipping record %d %s %s: %s\n", h.GetName(), rc.ID, h.Method, cleanURL(failedEndpoint), err)
			return err
		}
		return err
	}

	// TODO: perhaps expose the starting page number as a parameter for the task
	pageID := 1

	// we have infinite loop to account for potential pagination
	for {
		result, err := h.call(endpoint, rc)

		if err != nil {
			return handleErr(err, endpoint)
		}

		if output != nil {
			// Store headers in the context for downstream tasks to access
			// Header names are preserved as-is and stored with the http-header- prefix
			for headerName, headerValues := range result.Headers {
				contextKey := fmt.Sprintf(headerContextPrefix, headerName)
				rc.SetContextValue(contextKey, strings.Join(headerValues, "; "))
			}

			h.SendData(rc.Context, []byte(result.Data), output)
		}

		// if we do not have a way to define the next page, we bail...
		if h.NextPage == nil {
			break
		}

		// we move to the next page
		pageID++

		nextPage, err := h.NextPage.GetJQ(rc)
		if err != nil {
			return handleErr(err, endpoint)
		}
		nextPageInput, err := json.Marshal(result)
		if err != nil {
			return handleErr(err, endpoint)
		}
		nextPageData, err := nextPage.Execute(nextPageInput, map[string]any{
			`page_id`: pageID,
		})

		if err != nil {
			return handleErr(err, endpoint)
		}

		if nextPageData == nil {
			break
		}

		if nextPageString, ok := nextPageData.(string); ok {
			endpoint = nextPageString
		} else if nextPageMap, ok := nextPageData.(map[string]interface{}); ok {
			// Extract endpoint
			if endpointVal, ok := nextPageMap["endpoint"].(string); ok {
				endpoint = endpointVal
			}

			// Extract method
			if methodVal, ok := nextPageMap["method"].(string); ok {
				h.Method = methodVal
			}

			// Extract body
			if bodyVal, ok := nextPageMap["body"].(string); ok {
				h.Body = bodyVal
			}

			// Extract headers
			if headersVal, ok := nextPageMap["headers"].(map[string]interface{}); ok {
				if h.Headers == nil {
					h.Headers = make(map[string]string)
				}
				for k, v := range headersVal {
					if vStr, ok := v.(string); ok {
						h.Headers[k] = vStr
					}
				}
			}

			// Applied before the next iteration renders its templates, so pagination
			// can carry state a single response doesn't contain. JSON-encoded to
			// match task.Base, so `{{ context }}` renders the same either way.
			if contextVal, ok := nextPageMap["context"].(map[string]interface{}); ok {
				for name, value := range contextVal {
					encoded, err := json.Marshal(value)
					if err != nil {
						return fmt.Errorf("cannot set context value %s: %s", name, err)
					}
					rc.SetContextValue(name, string(encoded))
				}
			}
		} else {
			break
		}

	}

	return nil

}

func (h *httpCore) call(endpoint string, rc *record.Record) (*result, error) {

	var lastErr error
	var authRefreshed bool
	for attempt := 1; attempt <= h.MaxRetries; attempt++ {

		// set http request
		request, err := http.NewRequest(h.Method, endpoint, bytes.NewBuffer([]byte(h.Body)))
		if err != nil {
			lastErr = err
			if attempt < h.MaxRetries {
				continue
			}
			break
		}

		// set headers
		for k, v := range h.Headers {
			request.Header.Set(k, v)
		}

		// After the header copy so a header carried by next_page cannot keep a stale token.
		if h.Auth != nil && h.Oauth != nil {
			return nil, errAuthAndOAuth
		}
		var authToken string
		if h.Auth != nil {
			authToken, err = h.applyAuth(request, rc)
			if err != nil {
				return nil, err
			}
		} else if h.Oauth != nil {
			if err := h.oauth(endpoint, request, rc); err != nil {
				lastErr = err
				if attempt < h.MaxRetries {
					continue
				}
				break
			}
		}

		client := h.getClient()
		if h.Proxy != nil {
			transport, err := h.Proxy.getTransport()
			if err != nil {
				lastErr = err
				if attempt < h.MaxRetries {
					continue
				}
				break
			}
			jar, _ := cookiejar.New(nil)
			client = &http.Client{
				Timeout:       time.Duration(h.Timeout),
				Transport:     transport,
				Jar:           jar,
				CheckRedirect: dropAuthHeaderOnHostChange,
			}
		}

		response, err := client.Do(request)
		if err != nil {
			lastErr = err
			if attempt < h.MaxRetries {
				h.handleBackoff(attempt, response)
				continue
			}
			break
		}
		defer response.Body.Close()

		body, err := io.ReadAll(response.Body)
		if err != nil {
			lastErr = err
			if attempt < h.MaxRetries {
				continue
			}
			break
		}

		if h.ExpectedStatuses != nil {
			if code := response.StatusCode; !h.ExpectedStatuses.Has(code) {
				lastErr = fmt.Errorf("unexpected http response code [%v %s]: %s", code, http.StatusText(code), string(body))
				if h.Auth != nil && (code == http.StatusUnauthorized || code == http.StatusForbidden) {
					if err := h.invalidateAuth(rc, authToken); err != nil {
						return nil, err
					}
					// One refresh per call: a rejected replacement token fails the call.
					if authRefreshed {
						break
					}
					authRefreshed = true
				}
				if attempt < h.MaxRetries {
					h.handleBackoff(attempt, response)
					continue
				}
				break
			}
		}

		return &result{
			Data:    string(body),
			Headers: response.Header,
		}, nil
	}

	return nil, lastErr
}
