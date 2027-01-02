package runtime

import (
	"crypto/tls"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/lyeve-labs/lyeve-core/internal/config"
)

// Healthcheck probes /healthz on the address the Content API listens on, and
// exits the process: 0 when it answers 200, 1 otherwise. It is the container
// HEALTHCHECK command, which runs the binary a second time, so a main calls it
// before the engine boots.
func Healthcheck() {
	if !healthy() {
		os.Exit(1)
	}
	os.Exit(0)
}

// healthy probes the listener the environment and the configuration file
// describe. A certificate can also be stored in the database, which a probe
// does not open. The listener then serves TLS all the same and answers the
// plain request with 400, so that answer is worth one probe over TLS.
func healthy() bool {
	addr, useTLS := config.APIListener()
	status := probeStatus(addr, useTLS)
	if !useTLS && status == http.StatusBadRequest {
		status = probeStatus(addr, true)
	}
	return status == http.StatusOK
}

// probeStatus is the status /healthz answers at addr, or 0 for no answer.
func probeStatus(addr string, useTLS bool) int {
	url, client, err := healthcheckTarget(addr, useTLS)
	if err != nil {
		return 0
	}
	resp, err := client.Get(url)
	if err != nil {
		return 0
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// healthcheckTarget is the URL and client the healthcheck probes with. An
// address that names no host listens on every interface, so loopback reaches
// it. With TLS on the listener answers a plain request with 400, which would
// keep the container unhealthy forever. The certificate's names do not have to
// cover the address, so the probe checks liveness, not the chain.
func healthcheckTarget(addr string, useTLS bool) (string, *http.Client, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", nil, err
	}
	// The IPv6 wildcard takes IPv4 connections too, and a container with IPv6
	// off has no ::1 to dial.
	switch host {
	case "", "0.0.0.0", "::":
		host = "127.0.0.1"
	}
	target := net.JoinHostPort(host, port) + "/healthz"
	if !useTLS {
		return "http://" + target, http.DefaultClient, nil
	}
	return "https://" + target, &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}, //nolint:gosec // liveness probe of the engine's own listener, whose names need not cover this address
		},
	}, nil
}
