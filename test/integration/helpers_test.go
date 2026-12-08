package integration

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	dcpsql "github.com/Trendyol/go-dcp-sql"
	"github.com/Trendyol/go-dcp-sql/config"
	"github.com/Trendyol/go-dcp-sql/sql/client"
	dcpConfig "github.com/Trendyol/go-dcp/config"
	"github.com/couchbase/gocbcore/v10"
	_ "github.com/lib/pq"
)

type testEnv struct {
	pgHost string
	pgUser string
	pgPass string
	pgDB   string
	cbHost string
	cbUser string
	cbPass string
	pgPort uint16
}

func loadTestEnv() testEnv {
	envOr := func(k, def string) string {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
		return def
	}
	port := uint16(5432)
	if raw := strings.TrimSpace(os.Getenv("PG_PORT")); raw != "" {
		if p, err := strconv.ParseUint(raw, 10, 16); err == nil && p > 0 {
			port = uint16(p)
		}
	}
	return testEnv{
		pgHost: envOr("PG_HOST", "localhost"),
		pgPort: port,
		pgUser: envOr("PG_USER", "user"),
		pgPass: envOr("PG_PASSWORD", "password"),
		pgDB:   envOr("PG_DB", "example"),
		cbHost: envOr("CB_HOST", "localhost:8091"),
		cbUser: envOr("CB_USERNAME", "user"),
		cbPass: envOr("CB_PASSWORD", "password"),
	}
}

func waitFor(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(150 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for %s", timeout, desc)
}

func openPG(t *testing.T, env testEnv) *sql.DB {
	t.Helper()
	db, err := client.NewSQLClient(config.SQL{
		Host:           env.pgHost,
		Port:           env.pgPort,
		User:           env.pgUser,
		Password:       env.pgPass,
		DBName:         env.pgDB,
		DriverName:     "postgres",
		SslMode:        "disable",
		ConnectTimeout: 5 * time.Second,
		MaxOpenConns:   8,
		MaxIdleConns:   4,
	})
	if err != nil {
		t.Fatalf("NewSQLClient: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func waitForStack(t *testing.T, env testEnv) {
	t.Helper()
	hc := &http.Client{Timeout: 5 * time.Second}
	waitFor(t, 2*time.Minute, "couchbase dcp-test bucket ready", func() bool {
		req, err := http.NewRequestWithContext(
			context.Background(),
			http.MethodGet,
			fmt.Sprintf("http://%s/pools/default/buckets/dcp-test", env.cbHost),
			nil,
		)
		if err != nil {
			return false
		}
		req.SetBasicAuth(env.cbUser, env.cbPass)
		resp, err := hc.Do(req)
		if err != nil {
			return false
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK && strings.Contains(string(body), `"status":"healthy"`)
	})

	db := openPG(t, env)
	waitFor(t, 2*time.Minute, "postgres ready", func() bool {
		return client.Ping(context.Background(), db, 3*time.Second) == nil
	})
}

func truncateTable(t *testing.T, db *sql.DB, table string) {
	t.Helper()
	if err := config.ValidateSQLIdentifier(table, true); err != nil {
		t.Fatalf("invalid table %q: %v", table, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := db.ExecContext(ctx, "TRUNCATE TABLE "+table); err != nil {
		t.Fatalf("TRUNCATE TABLE %s: %v", table, err)
	}
}

func queryCount(t *testing.T, db *sql.DB, table string) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var n int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

func uniqueName(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
}

func pickFreePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("pickFreePort: %v", err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

func fetchMetrics(port int) (string, error) {
	hc := &http.Client{Timeout: 3 * time.Second}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/metrics", port), nil)
	if err != nil {
		return "", err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GET /metrics returned %d", resp.StatusCode)
	}
	data, err := io.ReadAll(resp.Body)
	return string(data), err
}

type cbAgent struct {
	agent *gocbcore.Agent
}

func newCBAgent(t *testing.T, env testEnv, bucket string) *cbAgent {
	t.Helper()
	agent, err := gocbcore.CreateAgent(&gocbcore.AgentConfig{
		UserAgent:  "go-dcp-sql-integration",
		SeedConfig: gocbcore.SeedConfig{HTTPAddrs: []string{env.cbHost}},
		BucketName: bucket,
		SecurityConfig: gocbcore.SecurityConfig{
			Auth: gocbcore.PasswordAuthProvider{Username: env.cbUser, Password: env.cbPass},
		},
		IoConfig: gocbcore.IoConfig{UseCollections: true},
	})
	if err != nil {
		t.Fatalf("CreateAgent(%s): %v", bucket, err)
	}
	t.Cleanup(func() { _ = agent.Close() })

	readyCh := make(chan error, 1)
	if _, err := agent.WaitUntilReady(
		time.Now().Add(30*time.Second),
		gocbcore.WaitUntilReadyOptions{},
		func(_ *gocbcore.WaitUntilReadyResult, e error) { readyCh <- e },
	); err != nil {
		t.Fatalf("WaitUntilReady(%s): %v", bucket, err)
	}
	if err := <-readyCh; err != nil {
		t.Fatalf("WaitUntilReady(%s) cb: %v", bucket, err)
	}
	return &cbAgent{agent: agent}
}

func (c *cbAgent) upsert(t *testing.T, scope, col, key string, value []byte, expiry uint32) {
	t.Helper()
	errCh := make(chan error, 1)
	if _, err := c.agent.Set(gocbcore.SetOptions{
		Key:            []byte(key),
		Value:          value,
		Expiry:         expiry,
		ScopeName:      scope,
		CollectionName: col,
		Deadline:       time.Now().Add(10 * time.Second),
	}, func(_ *gocbcore.StoreResult, e error) { errCh <- e }); err != nil {
		t.Fatalf("Set(%s): %v", key, err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("Set(%s) cb: %v", key, err)
	}
}

func (c *cbAgent) remove(t *testing.T, scope, col, key string) {
	t.Helper()
	errCh := make(chan error, 1)
	if _, err := c.agent.Delete(gocbcore.DeleteOptions{
		Key:            []byte(key),
		ScopeName:      scope,
		CollectionName: col,
		Deadline:       time.Now().Add(10 * time.Second),
	}, func(_ *gocbcore.DeleteResult, e error) { errCh <- e }); err != nil {
		t.Fatalf("Delete(%s): %v", key, err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("Delete(%s) cb: %v", key, err)
	}
}

func (c *cbAgent) touchLazyExpiry(scope, col, key string) {
	done := make(chan struct{})
	if _, err := c.agent.Get(gocbcore.GetOptions{
		Key:            []byte(key),
		ScopeName:      scope,
		CollectionName: col,
		Deadline:       time.Now().Add(5 * time.Second),
	}, func(_ *gocbcore.GetResult, _ error) { close(done) }); err == nil {
		<-done
	}
}

func cbFlushBucket(t *testing.T, env testEnv, bucket string) {
	t.Helper()
	flushURL := fmt.Sprintf("http://%s/pools/default/buckets/%s/controller/doFlush", env.cbHost, url.PathEscape(bucket))
	hc := &http.Client{Timeout: 30 * time.Second}
	waitFor(t, 45*time.Second, "flush bucket "+bucket, func() bool {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, flushURL, nil)
		if err != nil {
			return false
		}
		req.SetBasicAuth(env.cbUser, env.cbPass)
		resp, err := hc.Do(req)
		if err != nil {
			return false
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	})

	statsURL := fmt.Sprintf("http://%s/pools/default/buckets/%s", env.cbHost, url.PathEscape(bucket))
	waitFor(t, 30*time.Second, "bucket "+bucket+" empty", func() bool {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, statsURL, nil)
		if err != nil {
			return false
		}
		req.SetBasicAuth(env.cbUser, env.cbPass)
		resp, err := hc.Do(req)
		if err != nil {
			return false
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return false
		}
		var info struct {
			BasicStats struct {
				ItemCount int64 `json:"itemCount"`
			} `json:"basicStats"`
		}
		return json.NewDecoder(resp.Body).Decode(&info) == nil && info.BasicStats.ItemCount == 0
	})
}

func startConnectorAsync(t *testing.T, c dcpsql.Connector) func() {
	t.Helper()
	done := make(chan struct{})
	panicCh := make(chan any, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				panicCh <- r
			}
			close(done)
		}()
		c.Start()
	}()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			c.Close()
			select {
			case <-done:
			case <-time.After(30 * time.Second):
				t.Errorf("connector.Start did not exit within 30s after Close")
			}
			select {
			case r := <-panicCh:
				t.Errorf("connector.Start panicked: %v", r)
			default:
			}
		})
	}
	t.Cleanup(stop)
	return stop
}

func baseLiveConfig(env testEnv, bucket, groupName string, port int, sCfg config.SQL) *config.Connector {
	commitZero := time.Duration(0)
	if sCfg.Host == "" && sCfg.DSN == "" {
		sCfg.Host = env.pgHost
		sCfg.Port = env.pgPort
		sCfg.User = env.pgUser
		sCfg.Password = env.pgPass
		sCfg.DBName = env.pgDB
	}
	if sCfg.DriverName == "" {
		sCfg.DriverName = "postgres"
	}
	if sCfg.SslMode == "" {
		sCfg.SslMode = "disable"
	}
	if sCfg.BatchSizeLimit == 0 {
		sCfg.BatchSizeLimit = 200
	}
	if sCfg.BatchTickerDuration == 0 {
		sCfg.BatchTickerDuration = 100 * time.Millisecond
	}
	if sCfg.BatchCommitTickerDuration == nil {
		sCfg.BatchCommitTickerDuration = &commitZero
	}
	return &config.Connector{
		Dcp: dcpConfig.Dcp{
			Hosts:              []string{env.cbHost},
			Username:           env.cbUser,
			Password:           env.cbPass,
			BucketName:         bucket,
			RollbackMitigation: dcpConfig.RollbackMitigation{Disabled: true},
			API:                dcpConfig.API{Port: port},
			Dcp: dcpConfig.ExternalDcp{
				Group: dcpConfig.DCPGroup{
					Name: groupName,
					Membership: dcpConfig.DCPGroupMembership{
						Type:           "static",
						MemberNumber:   1,
						TotalMembers:   1,
						RebalanceDelay: 500 * time.Millisecond,
					},
				},
			},
			Metadata: dcpConfig.Metadata{
				Type:     "couchbase",
				ReadOnly: true,
				Config: map[string]string{
					"bucket":     "checkpoint-bucket-name",
					"scope":      "_default",
					"collection": "_default",
				},
			},
		},
		SQL: sCfg,
	}
}
