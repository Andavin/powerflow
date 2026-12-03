package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeExtQuestDB records ILP writes and DDL statements.
type fakeExtQuestDB struct {
	mu     sync.Mutex
	writes strings.Builder
	ddl    []string
	// liveTypes, when set, answers table_columns('<table>') queries.
	liveTypes map[string][][2]string
	// noTables makes every table_columns query fail as QuestDB does for a
	// table that doesn't exist.
	noTables bool
}

func newFakeExtQuestDB(t *testing.T) (*fakeExtQuestDB, QuestDBConfig) {
	t.Helper()
	f := &fakeExtQuestDB{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.URL.Path {
		case "/write":
			b, _ := io.ReadAll(r.Body)
			f.writes.Write(b)
			w.WriteHeader(http.StatusNoContent)
		case "/exec":
			q := r.URL.Query().Get("query")
			if f.noTables && strings.Contains(q, "table_columns(") {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"query":"...","error":"table does not exist [table=x]"}`))
				return
			}
			for table, cols := range f.liveTypes {
				if strings.Contains(q, "table_columns('"+table+"')") {
					var rows []string
					for _, c := range cols {
						rows = append(rows, `["`+c[0]+`","`+c[1]+`"]`)
					}
					_, _ = w.Write([]byte(`{"dataset":[` + strings.Join(rows, ",") + `]}`))
					return
				}
			}
			f.ddl = append(f.ddl, q)
			_, _ = w.Write([]byte(`{"ddl":"OK"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	cfg := QuestDBConfig{Host: u.Hostname(), HTTPPort: port, ILPPort: 9009, CreateTables: true,
		WriteInterval: "50ms", parsed: 50 * time.Millisecond}
	return f, cfg
}

func (f *fakeExtQuestDB) written() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.writes.String()
}

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestRunExt_PollsSourcesAndWritesExtTablesOnly(t *testing.T) {
	_, srv := newFakeWallConnector(t)
	qdb, qcfg := newFakeExtQuestDB(t)
	src := ExtSourceConfig{Type: "tesla-wall-connector", Address: strings.TrimPrefix(srv.URL, "http://")}
	if err := src.resolve(); err != nil {
		t.Fatal(err)
	}
	src.pollInterval = 20 * time.Millisecond
	cfg := &ExtConfig{QuestDB: qcfg, Sources: []ExtSourceConfig{src}}

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := runExt(ctx, cfg, quietLogger()); err != nil {
		t.Fatalf("runExt: %v", err)
	}

	got := qdb.written()
	for _, table := range []string{"ext_circuits,", "wall_connector_vitals,", "wall_connector_stats,"} {
		if !strings.Contains(got, table) {
			t.Errorf("no %s rows written; got:\n%.400s", strings.TrimSuffix(table, ","), got)
		}
	}
	for _, line := range strings.Split(strings.TrimSpace(got), "\n") {
		if !strings.HasPrefix(line, "ext_") && !strings.HasPrefix(line, "wall_connector_") {
			t.Errorf("wrote outside the ext tables: %.120s", line)
		}
	}
	ddl := strings.Join(qdb.ddl, "\n")
	if !strings.Contains(ddl, "CREATE TABLE IF NOT EXISTS ext_circuits") || strings.Contains(ddl, "TABLE IF NOT EXISTS circuits") {
		t.Errorf("DDL should create the ext tables and no SPAN table:\n%s", ddl)
	}
}

// One unreachable device must not stop the others from being written.
func TestRunExt_KeepsWritingWhenOneSourceFails(t *testing.T) {
	_, good := newFakeWallConnector(t)
	bad, badSrv := newFakeWallConnector(t)
	bad.status["/api/1/version"] = http.StatusServiceUnavailable
	qdb, qcfg := newFakeExtQuestDB(t)

	var sources []ExtSourceConfig
	for _, addr := range []string{good.URL, badSrv.URL} {
		s := ExtSourceConfig{Type: "tesla-wall-connector", Address: strings.TrimPrefix(addr, "http://"), ID: addr}
		if err := s.resolve(); err != nil {
			t.Fatal(err)
		}
		s.pollInterval = 20 * time.Millisecond
		sources = append(sources, s)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := runExt(ctx, &ExtConfig{QuestDB: qcfg, Sources: sources}, quietLogger()); err != nil {
		t.Fatalf("runExt: %v", err)
	}
	if got := qdb.written(); !strings.Contains(got, "ext_circuits,") {
		t.Errorf("the healthy charger wrote nothing while the other was down")
	}
}

type haltingSource struct{ polls int }

func (h *haltingSource) poll(context.Context, time.Time) ([]extLine, error) {
	h.polls++
	return nil, fmt.Errorf("%w: serial changed", errSourceHalted)
}
func (h *haltingSource) describe() string { return "halting" }

// A halted source will never recover on its own: stop polling it (and log it
// as stopped) instead of logging "retrying" forever.
func TestPollSource_StopsPollingAHaltedSource(t *testing.T) {
	src := &haltingSource{}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() {
		pollSource(ctx, src, 10*time.Millisecond, make(chan []extLine, 1), quietLogger())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(150 * time.Millisecond):
		t.Fatal("pollSource kept running after the source halted")
	}
	if src.polls != 1 {
		t.Errorf("polls = %d, want 1", src.polls)
	}
}

// ADD COLUMN IF NOT EXISTS never changes an existing column's type, so a type
// changed in a later release would have QuestDB reject that table's rows on
// every flush. Refuse to start instead, naming the column.
func TestRunExt_RefusesToStartWhenALiveColumnTypeDiffers(t *testing.T) {
	_, srv := newFakeWallConnector(t)
	qdb, qcfg := newFakeExtQuestDB(t)
	qdb.liveTypes = map[string][][2]string{
		"wall_connector_stats": {{"device_id", "SYMBOL"}, {"energy_wh", "DOUBLE"}},
	}
	src := ExtSourceConfig{Type: "tesla-wall-connector", Address: strings.TrimPrefix(srv.URL, "http://")}
	if err := src.resolve(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err := runExt(ctx, &ExtConfig{QuestDB: qcfg, Sources: []ExtSourceConfig{src}}, quietLogger())
	if err == nil || !strings.Contains(err.Error(), "wall_connector_stats.energy_wh") || !strings.Contains(err.Error(), "LONG") {
		t.Errorf("runExt error = %v, want a refusal naming wall_connector_stats.energy_wh and its expected type LONG", err)
	}
	if got := qdb.written(); got != "" {
		t.Errorf("wrote rows despite the type mismatch: %.200s", got)
	}
}

// A halted source must stay stopped. If the process exited once every source
// had halted, compose would restart it and the new process would trust
// whatever device answers first, undoing the serial check.
func TestServeExt_StaysUpWhenEverySourceHalts(t *testing.T) {
	_, qcfg := newFakeExtQuestDB(t)
	qw, err := NewQuestDBWriter(qcfg, "", quietLogger())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = serveExt(ctx, qw, []polledSource{{&haltingSource{}, 10 * time.Millisecond}}, 50*time.Millisecond, quietLogger())
	if err != nil {
		t.Fatalf("serveExt: %v", err)
	}
	if elapsed := time.Since(start); elapsed < 250*time.Millisecond {
		t.Errorf("serveExt returned after %s, before shutdown was asked for; it must stay up", elapsed)
	}
}

// With create_tables off, the tables may not exist yet (ILP creates them on the
// first write), and a legacy STRING column takes VARCHAR writes fine; neither
// may block startup.
func TestRunExt_ColumnCheckSkipsMissingTablesAndAcceptsStringForVarchar(t *testing.T) {
	for name, setup := range map[string]func(*fakeExtQuestDB, *QuestDBConfig){
		"tables not created yet": func(f *fakeExtQuestDB, c *QuestDBConfig) { f.noTables = true; c.CreateTables = false },
		"legacy STRING column": func(f *fakeExtQuestDB, c *QuestDBConfig) {
			f.liveTypes = map[string][][2]string{"wall_connector_stats": {{"firmware_version", "STRING"}}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, srv := newFakeWallConnector(t)
			qdb, qcfg := newFakeExtQuestDB(t)
			setup(qdb, &qcfg)
			src := ExtSourceConfig{Type: "tesla-wall-connector", Address: strings.TrimPrefix(srv.URL, "http://")}
			if err := src.resolve(); err != nil {
				t.Fatal(err)
			}
			src.pollInterval = 20 * time.Millisecond
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			if err := runExt(ctx, &ExtConfig{QuestDB: qcfg, Sources: []ExtSourceConfig{src}}, quietLogger()); err != nil {
				t.Fatalf("runExt refused to start: %v", err)
			}
			if !strings.Contains(qdb.written(), "ext_circuits,") {
				t.Errorf("no rows written")
			}
		})
	}
}
