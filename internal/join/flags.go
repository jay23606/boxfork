package join

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"

	"boxfork/internal/gpu"
)

// TokenEnv names the environment variable a daemon reads its join token
// from when no --join-token is given. A flag shows in the list of
// processes; a variable does not.
const TokenEnv = "BOXFORK_JOIN_TOKEN"

// Flags are the command-line flags of a daemon that joins a control service.
type Flags struct {
	control, token, cluster, ca string
	labels                      labelFlag
	insecure                    bool
}

// AddFlags adds the flags to fl.
func AddFlags(fl *flag.FlagSet) *Flags {
	f := &Flags{labels: labelFlag{}}
	fl.StringVar(&f.control, "join", "", "join the control service at this address, such as https://control.example.com:7443; the daemon opens connections to it and serves its API through them, so it needs no open port")
	fl.StringVar(&f.token, "join-token", "", "the join token that the control service made for this cluster (default: $"+TokenEnv+")")
	fl.StringVar(&f.cluster, "cluster-name", "", "the name of this cluster in the control service, as given to boxfork-control token")
	fl.Var(f.labels, "cluster-label", "a label of this cluster, as key=value, such as region=eu-west-1; the control service matches the placement of a new sandbox against them; may be repeated")
	fl.StringVar(&f.ca, "join-ca", "", "a file of PEM certificates to trust for an https control service, in place of the system's")
	fl.BoolVar(&f.insecure, "join-insecure", false, "permit an http:// --join address on another machine; the join token and every request then cross the network as plain text")
	return f
}

// Config returns how to join, or nil when --join was not given. The caller
// sets GPUs and Log.
func (f *Flags) Config(version string) (*Config, error) {
	token := f.token
	if token == "" {
		token = os.Getenv(TokenEnv)
	}
	if f.control == "" {
		if f.token != "" || f.cluster != "" || len(f.labels) > 0 || f.ca != "" || f.insecure {
			return nil, errors.New("--join-token, --cluster-name, --cluster-label, --join-ca and --join-insecure are for a daemon that joins a control service: give --join too")
		}
		return nil, nil
	}
	u, err := url.Parse(f.control)
	if err != nil {
		return nil, fmt.Errorf("--join: %w", err)
	}
	if token == "" {
		return nil, fmt.Errorf("--join needs the join token of the cluster: give --join-token or set %s", TokenEnv)
	}
	if f.cluster == "" {
		return nil, errors.New("--join needs --cluster-name")
	}
	c := &Config{Control: u, Insecure: f.insecure, Token: token, Cluster: f.cluster, Labels: f.labels, Version: version}
	if f.ca != "" {
		pem, err := os.ReadFile(f.ca)
		if err != nil {
			return nil, fmt.Errorf("--join-ca: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("--join-ca: %s holds no PEM certificate", f.ca)
		}
		c.TLS = &tls.Config{RootCAs: pool}
	}
	return c, c.check()
}

type labelFlag map[string]string

func (l labelFlag) String() string { return "" }
func (l labelFlag) Set(v string) error {
	k, val, err := ParseLabel(v)
	if err != nil {
		return err
	}
	l[k] = val
	return nil
}

// GPUs turns what a GPU allocator reports into what a Hello carries. A GPU
// is free when no sandbox holds it, no other program uses it and its driver
// lists it.
func GPUs(status []gpu.Status) []GPU {
	out := make([]GPU, len(status))
	for i, s := range status {
		out[i] = GPU{Name: s.Name, MemoryMB: s.MemoryMB, Free: s.SandboxID == "" && !s.Busy && !s.Missing}
	}
	return out
}
