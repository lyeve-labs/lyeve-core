package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
)

// newDeviceStartHandler is the handler alone, without the router. The public
// limiter in front of it paces each address and each /64, so through the
// router a test would wait minutes to reach the caps an attacker reaches by
// waiting.
func newDeviceStartHandler(t *testing.T) (*deviceLoginHandler, db.DB) {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test requires Docker (testcontainers)")
	}
	pool := testdb.Postgres(t)
	return &deviceLoginHandler{store: db.NewDeviceLoginStore(pool), consoleURL: "https://console.example.com", now: time.Now}, pool
}

func startFrom(h *deviceLoginHandler, remote string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/api/admin/auth/device", strings.NewReader(`{"client_name":"cli"}`))
	r.RemoteAddr = remote
	rec := httptest.NewRecorder()
	h.Start(rec, r)
	return rec
}

func TestDeviceLogin_StartRefusesTextAfterItsBody(t *testing.T) {
	h := &deviceLoginHandler{now: time.Now}
	for _, body := range []string{``, `{"client_name":"cli"} x`, `{"client_name":"cli"}{}`} {
		rec := httptest.NewRecorder()
		h.Start(rec, httptest.NewRequest(http.MethodPost, "/api/admin/auth/device", strings.NewReader(body)))
		assert.Equal(t, http.StatusBadRequest, rec.Code, "%q: %s", body, rec.Body.String())
	}
}

func TestDeviceLogin_OneIPv6BlockCannotShutOtherNetworksOut(t *testing.T) {
	h, _ := newDeviceStartHandler(t)
	refused := 0
	for n := 0; n < 100; n++ {
		for i := 0; i < deviceLoginPendingPerAddress; i++ {
			remote := fmt.Sprintf("[2001:db8:77:%x::%x]:5000", n, i+1)
			rec := startFrom(h, remote)
			switch rec.Code {
			case http.StatusOK:
			case http.StatusTooManyRequests:
				refused++
			default:
				t.Fatalf("start from %s answered %d: %s", remote, rec.Code, rec.Body.String())
			}
		}
	}
	assert.Positive(t, refused, "100 /64s in one /48 each opened their ten")
	for _, remote := range []string{"[2001:db8:78::1]:5000", "203.0.113.60:5000"} {
		rec := startFrom(h, remote)
		assert.Equal(t, http.StatusOK, rec.Code, "%s: %s", remote, rec.Body.String())
	}
}

func TestDeviceLogin_AFullInstallStillAdmitsANewNetwork(t *testing.T) {
	h, pool := newDeviceStartHandler(t)
	store := db.NewDeviceLoginStore(pool)
	now := time.Now().UTC()
	for n := 0; n < 100; n++ {
		ip := fmt.Sprintf("198.51.100.%d", n+1)
		for i := 0; i < deviceLoginPendingPerAddress; i++ {
			_, userCode, err := newDeviceCodes()
			require.NoError(t, err)
			require.NoError(t, store.Create(context.Background(), &domain.DeviceLogin{
				ID: uuid.New(), DeviceCodeHash: hashDeviceCode(uuid.NewString()), UserCode: userCode,
				ClientName: "seeded", RequesterIP: ip, RequesterNet: requesterNet(ip), PollInterval: 5, CreatedAt: now, ExpiresAt: now.Add(10 * time.Minute),
			}))
		}
	}
	rec := startFrom(h, "203.0.113.61:5000")
	require.Equal(t, http.StatusOK, rec.Code, "a new network on a full install: %s", rec.Body.String())
	rec = startFrom(h, "203.0.113.61:5000")
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code, "a network already waiting on a full install: %s", rec.Body.String())
}

func TestDeviceLogin_ConcurrentStartsFromOneNetworkHoldTheCap(t *testing.T) {
	h, _ := newDeviceStartHandler(t)
	const starts = 40
	var wg sync.WaitGroup
	statuses := make([]int, starts)
	for i := 0; i < starts; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			statuses[i] = startFrom(h, fmt.Sprintf("[2001:db8:79:1::%x]:5000", i+1)).Code
		}(i)
	}
	wg.Wait()
	ok := 0
	for _, s := range statuses {
		if s == http.StatusOK {
			ok++
		}
	}
	assert.Equal(t, deviceLoginPendingPerAddress, ok, "statuses %v", statuses)
}

func TestRequesterBlock(t *testing.T) {
	assert.Equal(t, "203.0.113.7", requesterBlock("203.0.113.7"))
	assert.Equal(t, "203.0.113.7", requesterBlock("::ffff:203.0.113.7"))
	assert.Equal(t, "2001:db8:1::/48", requesterBlock("2001:db8:1:2:aaaa:bbbb:cccc:dddd"))
	assert.Equal(t, "not-an-ip", requesterBlock("not-an-ip"))
}
