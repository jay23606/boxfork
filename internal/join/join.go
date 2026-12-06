// Package join connects a daemon to a control service that serves the API of
// many daemons at one address. The daemon dials out, so it needs no port
// that the control service can reach.
//
// A daemon keeps a few idle connections open to the control service, each
// opened with an HTTP upgrade that carries its join token and a Hello. The
// control service writes one HTTP request onto an idle connection. The
// daemon serves exactly that request with its own API handler, which makes a
// streamed command and an upgraded connection work as they do on a direct
// connection, and then the connection closes. The daemon dials a new one as
// soon as a request arrives on one, so the control service does not run out.
//
// Serve is the daemon's half and Hub the control service's half.
package join

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const (
	// Protocol is the value of the Upgrade header that opens a tunnel.
	Protocol = "boxfork-join/1"
	// Path is where a control service takes tunnels.
	Path = "/v1/join"
	// HelloHeader carries the Hello of the daemon, as JSON in base64url.
	HelloHeader = "X-Boxfork-Hello"
	// DefaultIdle is how many idle connections a daemon keeps open.
	DefaultIdle = 4
)

// Hello is what a daemon says of itself each time it opens a connection. The
// control service keeps the last one of each cluster.
type Hello struct {
	// Cluster is the name the control service knows the daemon by.
	Cluster string `json:"cluster"`
	// Labels are what a create's placement is matched against, such as
	// region=eu-west-1 or cloud=aws.
	Labels  map[string]string `json:"labels,omitempty"`
	Version string            `json:"version,omitempty"`
	// GPUs are the daemon's GPUs as they were when the connection opened.
	GPUs []GPU `json:"gpus,omitempty"`
}

// GPU is one GPU of a cluster, as its daemon reports it.
type GPU struct {
	Name     string `json:"name"`
	MemoryMB int    `json:"memory_mb"`
	// Free is true when no sandbox and no other program uses it.
	Free bool `json:"free"`
}

// Check refuses a Hello with a name or a label the control service cannot
// keep.
func (h Hello) Check() error {
	if err := CheckName(h.Cluster); err != nil {
		return err
	}
	for k, v := range h.Labels {
		if err := checkLabel(k, v); err != nil {
			return err
		}
	}
	return nil
}

// CheckName refuses a cluster name that is not a DNS label: 1 to 63
// lower-case letters, digits and '-', with a letter or a digit at each end.
// The name is the host of the address the control service sends a
// cluster's requests to.
func CheckName(name string) error {
	ok := len(name) >= 1 && len(name) <= 63 && name[0] != '-' && name[len(name)-1] != '-'
	for _, c := range name {
		ok = ok && (c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-')
	}
	if !ok {
		return fmt.Errorf("the cluster name %q is not permitted: use 1 to 63 lower-case letters, digits and '-', with a letter or a digit at each end", name)
	}
	return nil
}

// ParseLabel reads a label written key=value.
func ParseLabel(s string) (key, value string, err error) {
	key, value, ok := strings.Cut(s, "=")
	if !ok {
		return "", "", fmt.Errorf("write the label %q as key=value", s)
	}
	return key, value, checkLabel(key, value)
}

func checkLabel(key, value string) error {
	if key == "" || len(key) > 63 || len(value) > 63 || !labelChars(key, "./-_") || !labelChars(value, ".-_") {
		return fmt.Errorf("the label %s=%s is not permitted: a key has 1 to 63 letters, digits and '._-/', a value up to 63 letters, digits and '._-'", key, value)
	}
	return nil
}

func labelChars(s, more string) bool {
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune(more, c)) {
			return false
		}
	}
	return true
}

func encodeHello(h Hello) (string, error) {
	raw, err := json.Marshal(h)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func decodeHello(s string) (Hello, error) {
	var h Hello
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return h, errors.New("the " + HelloHeader + " header is not base64url")
	}
	if err := json.Unmarshal(raw, &h); err != nil {
		return h, errors.New("the " + HelloHeader + " header is not a Hello: " + err.Error())
	}
	return h, h.Check()
}
