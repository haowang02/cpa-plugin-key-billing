package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"cpa-key-billing/internal/billing"
)

func TestReferenceLabMigrationKeepsPricesUsableUntilResync(t *testing.T) {
	raw, err := os.ReadFile("../billing/testdata/models_dev_prices.json")
	if err != nil {
		t.Fatal(err)
	}
	var downloads int
	download := func(context.Context) ([]byte, error) {
		downloads++
		return raw, nil
	}
	path := filepath.Join(t.TempDir(), "state.db")
	open := func(path string) (billing.Repository, error) { return Open(path, nil) }
	cfg := billing.DefaultConfig()
	cfg.StateFile = path
	store := billing.NewStore(open, download)
	if err := store.Configure(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnsureReferencePrices(); err != nil {
		t.Fatal(err)
	}
	store.Close()

	legacy, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	dropTokenDetailColumns(t, legacy)
	if _, err := legacy.Exec(`
        ALTER TABLE reference_prices DROP COLUMN lab_id;
        ALTER TABLE reference_prices DROP COLUMN lab_name;
        DROP TABLE credential_test_models;
        PRAGMA user_version = 27;
    `); err != nil {
		t.Fatal(err)
	}
	legacy.Close()

	downloads = 0
	migrated := billing.NewStore(open, download)
	defer migrated.Close()
	if err := migrated.Configure(cfg); err != nil {
		t.Fatal(err)
	}
	if metadata := migrated.ReferencePriceMetadata(); !metadata.Usable || metadata.ContentHash != "" {
		t.Fatalf("migrated reference metadata = %+v", metadata)
	}
	rows, err := migrated.ModelPriceRows([]string{"gpt-4o"}, false)
	if err != nil || len(rows) != 1 || rows[0].Source != billing.PriceSourceReference || rows[0].Lab != (billing.ModelLab{}) || downloads != 0 {
		t.Fatalf("migrated rows = %+v, downloads = %d, err = %v", rows, downloads, err)
	}
	if _, err := migrated.EnsureReferencePrices(); err != nil || downloads != 1 {
		t.Fatalf("resync downloads = %d, err = %v", downloads, err)
	}
	rows, err = migrated.ModelPriceRows([]string{"gpt-4o"}, false)
	if err != nil || len(rows) != 1 || rows[0].Lab != (billing.ModelLab{ID: "openai", Name: "openai"}) {
		t.Fatalf("resynced rows = %+v, err = %v", rows, err)
	}
}

func TestV12PriceMigrationPreservesModelIDsAndHistory(t *testing.T) {
	for _, modelIDs := range [][]string{
		{"model-a", "model-b"},
		{"gpt-*", "model?"},
	} {
		t.Run(modelIDs[0], func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "v12.db")
			legacy, err := sql.Open("sqlite3", path)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := legacy.Exec(legacyPricingSchemaSQL + "PRAGMA user_version=12;"); err != nil {
				t.Fatal(err)
			}
			for position, modelID := range modelIDs {
				if _, err := legacy.Exec("INSERT INTO prices(position,pattern) VALUES(?,?)", position, modelID); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := legacy.Exec(`INSERT INTO credentials VALUES('auth','codex','user@example.com','old format');
				INSERT INTO request_events(at,scope,auth_index,failed) VALUES(1,'old-key','auth',1),(2,'old-key','auth',0)`); err != nil {
				t.Fatal(err)
			}
			if err := legacy.Close(); err != nil {
				t.Fatal(err)
			}
			database, err := Open(path, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer database.Close()
			assertMigratedSchema(t, database)
			state := mustLoad(t, database).State
			if len(state.Prices) != len(modelIDs) {
				t.Fatalf("prices lost: %+v", state.Prices)
			}
			for _, modelID := range modelIDs {
				price := state.Prices[billing.NormalizeModelID(modelID)]
				if price.ModelID != modelID || price.InputPer1M != 0 || price.OutputPer1M != 0 {
					t.Fatalf("price changed: %+v", price)
				}
			}
			var events int
			if err := database.db.QueryRow("SELECT count(*) FROM request_events WHERE provider='codex' AND account='user@example.com'").Scan(&events); err != nil || events != 2 {
				t.Fatalf("usage history changed: events=%d err=%v", events, err)
			}
		})
	}
}

func TestV10V11PricingMigrationIsAtomicAndPreservesLegacyJSON(t *testing.T) {
	for _, version := range []int{10, 11} {
		for _, conflict := range []string{"", "reference-prices", "credentials", "response-headers"} {
			t.Run(fmt.Sprintf("v%d/conflict=%s", version, conflict), func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "legacy.db")
				raw, err := sql.Open("sqlite3", path)
				if err != nil {
					t.Fatal(err)
				}
				defer raw.Close()
				old := legacyPricingSchemaSQL
				old += `ALTER TABLE plans ADD COLUMN period_kind TEXT NOT NULL DEFAULT 'monthly';
INSERT INTO plans(position,id,name,amount_usd) VALUES(0,'plan','legacy plan',100);
INSERT INTO prices(position,pattern) VALUES(0,'model-a');
INSERT INTO credentials VALUES('auth','codex','user@example.com','old format');
INSERT INTO request_events(id,at,scope,auth_index,failed) VALUES(1,1,'legacy-scope','auth',1),(2,2,'legacy-scope','auth',0);
INSERT INTO request_errors(request_event_id,status_code,reason,body) VALUES(1,502,'HTTP 502','{"error":"preserved"}');`
				if version == 10 {
					old += `DROP TABLE routes;
ALTER TABLE api_keys DROP COLUMN route_bindings_json;
CREATE TABLE model_groups(position INTEGER,id TEXT,name TEXT);
CREATE TABLE model_group_models(position INTEGER,group_id TEXT,model TEXT);
CREATE TABLE key_model_groups(position INTEGER,scope TEXT,group_id TEXT);
CREATE TABLE key_allowed_models(position INTEGER,scope TEXT,model TEXT);
INSERT INTO api_keys(scope,plan_id,cycle_spent_usd) VALUES('legacy-scope','plan',4.5);
INSERT INTO model_groups VALUES(0,'group','Legacy group');
INSERT INTO model_group_models VALUES(0,'group','model-a');
INSERT INTO key_model_groups VALUES(0,'legacy-scope','group');
INSERT INTO key_allowed_models VALUES(0,'legacy-scope','other-model');`
				} else {
					old += `INSERT INTO api_keys(scope,plan_id,cycle_spent_usd,route_bindings_json)
VALUES('legacy-scope','plan',4.5,'[{"kind":"model","value":"model-a"}]');`
				}
				old += `UPDATE api_keys SET cycle_plan_id='plan',cycle_start_at=1,cycle_end_at=2592000000000001;`
				old += `INSERT INTO plans(position,id,name,amount_usd,period_kind) VALUES(1,'legacy-zero','Legacy',20,'never');
                    INSERT INTO api_keys(scope,plan_id,cycle_plan_id,cycle_start_at,cycle_spent_usd) VALUES('zero-active','legacy-zero','legacy-zero',123456789,2);
                    INSERT INTO api_keys(scope,plan_id) VALUES('zero-idle','legacy-zero');`
				if version == 11 {
					old += `UPDATE api_keys SET route_bindings_json='[]' WHERE scope IN ('zero-active','zero-idle');`
				}

				if conflict == "reference-prices" {
					// Fail after the earlier migration steps have transformed legacy
					// bindings and periods, proving the entire chain rolls back.
					old += `CREATE TABLE reference_prices_metadata(marker TEXT); INSERT INTO reference_prices_metadata VALUES('keep');`
				}
				if conflict == "response-headers" {
					old += `ALTER TABLE request_events ADD COLUMN response_headers_json TEXT NOT NULL DEFAULT '{}';`
				}
				if conflict == "credentials" {
					old += `ALTER TABLE credentials ADD COLUMN unknown_field TEXT;`
				}
				old += fmt.Sprintf("PRAGMA user_version=%d;", version)
				if _, err := raw.Exec(old); err != nil {
					t.Fatal(err)
				}
				d, err := Open(path, nil)
				if conflict != "" {
					if err == nil {
						d.Close()
						t.Fatal("incompatible legacy schema accepted")
					}
					var preservedVersion int
					if err := raw.QueryRow("PRAGMA user_version").Scan(&preservedVersion); err != nil || preservedVersion != version {
						t.Fatal("version was not rolled back", preservedVersion, err)
					}
					var id, kind string
					if err := raw.QueryRow("SELECT pattern FROM prices").Scan(&id); err != nil || id != "model-a" {
						t.Fatal("legacy price schema was not restored", id, err)
					}
					if err := raw.QueryRow("SELECT period_kind FROM plans").Scan(&kind); err != nil || kind != "monthly" {
						t.Fatal("legacy period schema was not restored", kind, err)
					}
					if version == 10 {
						if err := raw.QueryRow("SELECT id FROM model_groups").Scan(&id); err != nil || id != "group" {
							t.Fatal("legacy table was lost", id, err)
						}
					} else if err := raw.QueryRow("SELECT route_bindings_json FROM api_keys").Scan(&id); err != nil || !strings.HasPrefix(id, "[") {
						t.Fatal("legacy JSON was not restored", id, err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				defer d.Close()
				assertMigratedSchema(t, d)
				var accounts int
				if err := raw.QueryRow("SELECT count(*) FROM request_events WHERE provider='codex' AND account='user@example.com'").Scan(&accounts); err != nil || accounts != 2 {
					t.Fatal("event accounts were not migrated", accounts, err)
				}
				snapshot, err := d.Load(time.Time{}, time.Time{})
				if err != nil {
					t.Fatal(err)
				}
				if snapshot.RequestEventCount != 2 || len(snapshot.State.Prices) != 1 || snapshot.State.Prices["model-a"].ModelID != "model-a" || snapshot.State.Prices["model-a"].InputPer1M != 0 || snapshot.State.Plans[0].Windows[0].PeriodSeconds != 2592000 {
					t.Fatal("history or prices changed", snapshot)
				}
				converted := snapshot.State.FindPlan("legacy-zero")
				cycle := snapshot.State.Keys["zero-active"].Cycles["default"]
				if converted.Windows[0].PeriodSeconds != 365*24*3600 || cycle.Spending.USD != 2 ||
					!cycle.EndAt.Equal(time.Unix(0, 123456789).Add(365*24*time.Hour)) || len(snapshot.State.Keys["zero-idle"].Cycles) != 0 {
					t.Fatal("zero-period migration changed consumption or started an idle window")
				}
				key := snapshot.State.Keys["legacy-scope"]
				if key == nil || key.Cycles["default"].Spending.USD != 4.5 || (len(key.RouteBindings.Models) == 0 && len(key.RouteBindings.RouteIDs) == 0) {
					t.Fatal("legacy key state was lost", key)
				}
				var status int
				var body string
				if err := raw.QueryRow("SELECT status_code, body FROM request_errors WHERE request_event_id=1").Scan(&status, &body); err != nil ||
					status != 502 || body != `{"error":"preserved"}` {
					t.Fatal("failed event details were lost", status, body, err)
				}
			})
		}
	}
}

// Each migration must produce the same reference-price tables and index as a
// fresh database, including the absence of any derived alias table.
func assertMigratedSchema(t *testing.T, migrated *DB) {
	t.Helper()
	var reports int
	if err := migrated.db.QueryRow("SELECT count(*) FROM quota_reports").Scan(&reports); err != nil || reports != 0 {
		t.Fatal("historical quota must remain unreported", reports, err)
	}
	fresh := openTestDB(t)
	readSchema := func(database *DB) string {
		rows, err := database.db.Query(`
            SELECT sql FROM sqlite_master
            WHERE name LIKE 'reference_price%' AND sql IS NOT NULL ORDER BY name
        `)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var statements []string
		for rows.Next() {
			var statement string
			if err := rows.Scan(&statement); err != nil {
				t.Fatal(err)
			}
			statements = append(statements, strings.Join(strings.Fields(statement), " "))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return strings.Join(statements, "\n")
	}
	if got, want := readSchema(migrated), readSchema(fresh); got != want {
		t.Fatalf("migrated reference schema differs from fresh schema:\ngot: %s\nwant: %s", got, want)
	}
}

// Fixed v12 schema: later schema changes must not alter migration input.
const legacyPricingSchemaSQL = `
CREATE TABLE api_keys (
	scope                 TEXT    PRIMARY KEY,
	preview               TEXT    NOT NULL DEFAULT '',
	label                 TEXT    NOT NULL DEFAULT '',
	in_config             INTEGER NOT NULL DEFAULT 0,
	deleted_at            INTEGER NOT NULL DEFAULT 0,
	plan_id               TEXT    NOT NULL DEFAULT '',
	concurrency_limit      INTEGER NOT NULL DEFAULT 0,
	cycle_plan_id         TEXT    NOT NULL DEFAULT '',
	cycle_start_at        INTEGER NOT NULL DEFAULT 0,
	cycle_end_at          INTEGER NOT NULL DEFAULT 0,
	cycle_spent_usd       REAL    NOT NULL DEFAULT 0,
	route_bindings_json   TEXT    NOT NULL DEFAULT '{}'
);

CREATE TABLE routes (
	position INTEGER PRIMARY KEY,
	id       TEXT    NOT NULL UNIQUE,
	name     TEXT    NOT NULL DEFAULT '',
	rule_json TEXT   NOT NULL DEFAULT '{}'
);

CREATE TABLE plans (
	position       INTEGER PRIMARY KEY,
	id             TEXT    NOT NULL UNIQUE,
	name           TEXT    NOT NULL DEFAULT '',
	amount_usd     REAL    NOT NULL DEFAULT 0,
	period_seconds INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE prices (
	position                        INTEGER PRIMARY KEY,
	pattern                         TEXT    NOT NULL,
	input_per_1m                    REAL    NOT NULL DEFAULT 0,
	output_per_1m                   REAL    NOT NULL DEFAULT 0,
	cache_read_per_1m               REAL,
	cache_write_per_1m              REAL,
	long_context_threshold          INTEGER,
	long_context_input_per_1m       REAL,
	long_context_output_per_1m      REAL,
	long_context_cache_read_per_1m  REAL,
	long_context_cache_write_per_1m REAL
);

CREATE TABLE credentials (
	auth_index TEXT PRIMARY KEY,
	provider   TEXT NOT NULL DEFAULT '',
	account    TEXT NOT NULL DEFAULT '',
	name       TEXT NOT NULL DEFAULT ''
);

CREATE TABLE request_events (
	id                          INTEGER PRIMARY KEY AUTOINCREMENT,
	at                          INTEGER NOT NULL,
	scope                       TEXT    NOT NULL,
	auth_index                  TEXT    NOT NULL DEFAULT '',
	provider                    TEXT    NOT NULL DEFAULT '',
	executor_type               TEXT    NOT NULL DEFAULT '',
	reasoning_effort            TEXT    NOT NULL DEFAULT '',
	service_tier                TEXT    NOT NULL DEFAULT '',
	upstream_model              TEXT    NOT NULL DEFAULT '',
	billing_model               TEXT    NOT NULL DEFAULT '',
	failed                      INTEGER NOT NULL DEFAULT 0,
	latency_ms                  INTEGER NOT NULL DEFAULT 0,
	ttft_ms                     INTEGER NOT NULL DEFAULT 0,
	accounting_quality          TEXT    NOT NULL DEFAULT '',
	price_source                TEXT    NOT NULL DEFAULT '',
	reasoning_tokens            INTEGER NOT NULL DEFAULT 0,
	total_usd                   REAL    NOT NULL DEFAULT 0,
	uncached_input_usd          REAL    NOT NULL DEFAULT 0,
	cache_read_usd              REAL    NOT NULL DEFAULT 0,
	cache_write_usd             REAL    NOT NULL DEFAULT 0,
	output_usd                  REAL    NOT NULL DEFAULT 0,
	uncached_input_tokens       INTEGER NOT NULL DEFAULT 0,
	cache_read_tokens           INTEGER NOT NULL DEFAULT 0,
	cache_write_tokens          INTEGER NOT NULL DEFAULT 0,
	billed_output_tokens        INTEGER NOT NULL DEFAULT 0,
	tiered                      INTEGER NOT NULL DEFAULT 0,
	long_context                INTEGER NOT NULL DEFAULT 0,
	threshold_input_tokens      INTEGER NOT NULL DEFAULT 0,
	applied_input_per_1m        REAL    NOT NULL DEFAULT 0,
	applied_output_per_1m       REAL    NOT NULL DEFAULT 0,
	applied_cache_read_per_1m   REAL    NOT NULL DEFAULT 0,
	applied_cache_write_per_1m  REAL    NOT NULL DEFAULT 0
);

CREATE INDEX request_events_at ON request_events(at);
CREATE INDEX request_events_scope_at ON request_events(scope, at);
CREATE INDEX request_events_model_at ON request_events(billing_model, at);
CREATE INDEX request_events_auth_at ON request_events(auth_index, at);

CREATE TABLE request_errors (
	request_event_id INTEGER PRIMARY KEY REFERENCES request_events(id) ON DELETE CASCADE,
	status_code      INTEGER NOT NULL DEFAULT 0,
	error_type       TEXT    NOT NULL DEFAULT '',
	reason           TEXT    NOT NULL DEFAULT '',
	body             TEXT    NOT NULL DEFAULT ''
);

CREATE INDEX request_errors_status ON request_errors(status_code);
CREATE INDEX request_errors_type ON request_errors(error_type);

CREATE TABLE plugin_logs (
	id      INTEGER PRIMARY KEY AUTOINCREMENT,
	at      INTEGER NOT NULL,
	level   TEXT    NOT NULL DEFAULT '',
	message TEXT    NOT NULL DEFAULT ''
);

CREATE INDEX plugin_logs_at ON plugin_logs(at);
`

func TestV13CredentialMigrationAndRollback(t *testing.T) {
	for _, scenario := range []struct{ name, sql string }{
		{"migrate", ""},
		{"incompatible-table", "ALTER TABLE credentials ADD COLUMN unknown_field TEXT"},
		{"update-failure", "CREATE TRIGGER reject_update BEFORE UPDATE ON request_events BEGIN SELECT RAISE(ABORT, 'dummy failure'); END"},
		{"config-table-conflict", "CREATE TABLE config_credentials(marker TEXT); INSERT INTO config_credentials VALUES('keep')"},
		{"index-name-conflict", "DROP INDEX request_events_at; CREATE TABLE request_events_at(marker TEXT)"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "v13.db")
			raw, err := sql.Open("sqlite3", path)
			if err != nil {
				t.Fatal(err)
			}
			defer raw.Close()
			if _, err := raw.Exec(legacyPricingSchemaSQL); err != nil {
				t.Fatal(err)
			}
			fixture := &DB{db: raw}
			if err := fixture.transact(func(tx *sql.Tx) error {
				if err := migrateModelPricing(tx); err != nil {
					return err
				}
				return migrateQuotaWindows(tx)
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := raw.Exec(`PRAGMA user_version=13;
				INSERT INTO credentials VALUES('auth','codex','user@example.com','old format');
				INSERT INTO request_events(id,at,scope,auth_index,provider,failed,total_usd) VALUES
					(1,1,'s','auth','',0,2.5),(2,2,'s','auth','historical-provider',1,0),(3,3,'s','','',0,0);
				INSERT INTO request_errors(request_event_id,status_code,body) VALUES(2,502,'preserved failure');
			` + scenario.sql); err != nil {
				t.Fatal(err)
			}
			database, err := Open(path, nil)
			if scenario.sql != "" {
				if err == nil {
					database.Close()
					t.Fatal("incompatible migration succeeded")
				}
				var version, columns, events int
				var provider, account string
				if err := raw.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 13 {
					t.Fatal("schema version was not rolled back", version, err)
				}
				if err := raw.QueryRow("SELECT count(*) FROM pragma_table_info('request_events') WHERE name='account'").Scan(&columns); err != nil || columns != 0 {
					t.Fatal("account column was not rolled back", columns, err)
				}
				if err := raw.QueryRow("SELECT provider FROM request_events WHERE id=1").Scan(&provider); err != nil || provider != "" {
					t.Fatal("event provider was not rolled back", provider, err)
				}
				if err := raw.QueryRow("SELECT account FROM credentials WHERE auth_index='auth'").Scan(&account); err != nil || account != "user@example.com" {
					t.Fatal("old credential was lost", account, err)
				}
				if err := raw.QueryRow("SELECT count(*) FROM request_events").Scan(&events); err != nil || events != 3 {
					t.Fatal("history was lost", events, err)
				}
				if scenario.name == "config-table-conflict" {
					var marker string
					if err := raw.QueryRow("SELECT marker FROM config_credentials").Scan(&marker); err != nil || marker != "keep" {
						t.Fatal("incompatible config table was lost", marker, err)
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := database.Close(); err != nil {
				t.Fatal(err)
			}
			database = openDatabase(t, path)
			var version, credentials int
			if err := raw.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
				t.Fatal("incorrect schema version", version, err)
			}
			if err := raw.QueryRow("SELECT count(*) FROM sqlite_master WHERE name='credentials'").Scan(&credentials); err != nil || credentials != 0 {
				t.Fatal("old credentials table remains", credentials, err)
			}
			if err := raw.QueryRow("SELECT count(*) FROM config_credentials").Scan(&credentials); err != nil || credentials != 0 {
				t.Fatal("config snapshot must start empty", credentials, err)
			}
			view, err := database.RequestEvents(billing.RequestEventQuery{}, time.Time{})
			if err != nil || len(view.Entries) != 3 || view.Total != 3 || view.Statuses.Failed != 1 {
				t.Fatalf("migrated events = %+v, err = %v", view, err)
			}
			for i, want := range []struct{ provider, account string }{
				{"", ""}, {"historical-provider", "user@example.com"}, {"codex", "user@example.com"},
			} {
				if row := view.Entries[i]; row.ID != int64(3-i) || row.Provider != want.provider || row.Account != want.account {
					t.Fatalf("migrated event = %+v", row)
				}
			}
			if view.Entries[2].Cost.Total != 2.5 || view.Entries[1].Cost.Total != 0 || view.Entries[0].Cost.Total != 0 {
				t.Fatal("historical costs changed")
			}
			errors, err := database.RequestErrors(billing.RequestErrorQuery{}, time.Time{})
			if err != nil || len(errors.Entries) != 1 || errors.Entries[0].ID != 2 ||
				errors.Entries[0].StatusCode != 502 || errors.Entries[0].Body != "preserved failure" {
				t.Fatalf("migrated errors = %+v, err = %v", errors, err)
			}
		})
	}
}

func TestV12QuotaWindowsMigrationAndRollback(t *testing.T) {
	for _, scenario := range []string{"", "zero period", "missing cycle time", "mixed format"} {
		t.Run(scenario, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "old.db")
			raw, err := sql.Open("sqlite3", path)
			if err != nil {
				t.Fatal(err)
			}
			defer raw.Close()
			if _, err := raw.Exec(legacyPricingSchemaSQL); err != nil {
				t.Fatal(err)
			}
			start := time.Date(2026, 8, 1, 2, 3, 4, 567890123, time.UTC)
			if _, err := raw.Exec(`INSERT INTO plans(position,id,name,amount_usd,period_seconds) VALUES(0,'p','Team',5,3600);
                    INSERT INTO request_events(at,scope,failed) VALUES(1,'s',1),(2,'s',0);`); err != nil {
				t.Fatal(err)
			}
			if _, err := raw.Exec(`INSERT INTO api_keys(scope,preview,deleted_at,plan_id,cycle_plan_id,cycle_start_at,cycle_end_at,cycle_spent_usd)
                    VALUES('s','unknown',1,'p','p',?,?,7.5)`, start.UnixNano(), start.Add(time.Hour).UnixNano()); err != nil {
				t.Fatal(err)
			}
			if scenario == "mixed format" {
				_, err = raw.Exec("ALTER TABLE plans ADD COLUMN windows_json TEXT")
			}
			if scenario == "zero period" {
				_, err = raw.Exec("UPDATE plans SET period_seconds=0; UPDATE api_keys SET cycle_end_at=0;")
			}
			if scenario == "missing cycle time" {
				_, err = raw.Exec("UPDATE api_keys SET cycle_start_at=0")
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := raw.Exec("PRAGMA user_version=12"); err != nil {
				t.Fatal(err)
			}
			database, err := Open(path, nil)
			if scenario == "missing cycle time" || scenario == "mixed format" {
				if err == nil {
					database.Close()
					t.Fatal("corrupt legacy data accepted")
				}
				var spent float64
				var currentVersion int
				if err := raw.QueryRow("SELECT cycle_spent_usd FROM api_keys").Scan(&spent); err != nil || spent != 7.5 {
					t.Fatal("rollback lost data", err)
				}
				if err := raw.QueryRow("PRAGMA user_version").Scan(&currentVersion); err != nil || currentVersion != 12 {
					t.Fatal("version was not rolled back", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			snapshot := mustLoad(t, database)
			cycle := snapshot.State.Keys["s"].Cycles["default"]
			expectedPeriod := int64(3600)
			if scenario == "zero period" {
				expectedPeriod = 365 * 24 * 3600
			}
			if snapshot.State.Plans[0].Windows[0].PeriodSeconds != expectedPeriod {
				t.Fatal("incorrect migrated period")
			}
			if !cycle.StartAt.Equal(start) || !cycle.EndAt.Equal(start.Add(time.Duration(expectedPeriod)*time.Second)) || cycle.Spending.USD != 7.5 || snapshot.RequestEventCount != 2 || snapshot.State.Keys["s"].DeletedAt.IsZero() {
				t.Fatalf("migration lost state: %+v", snapshot)
			}
			database.Close()
			reopened, err := Open(path, nil)
			if err != nil {
				t.Fatal(err)
			}
			reopened.Close()
		})
	}
}

func TestRequestEventMetadataMigrationAndRollback(t *testing.T) {
	for _, version := range []int{12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23} {
		for _, conflict := range []bool{false, true} {
			t.Run(fmt.Sprintf("v%d/conflict=%v", version, conflict), func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "legacy.db")
				raw, err := sql.Open("sqlite3", path)
				if err != nil {
					t.Fatal(err)
				}
				defer raw.Close()
				if _, err := raw.Exec(legacyPricingSchemaSQL); err != nil {
					t.Fatal(err)
				}
				fixture := &DB{db: raw}
				if err := fixture.transact(func(tx *sql.Tx) error {
					for _, step := range []struct {
						version int
						apply   func(*sql.Tx) error
					}{
						{13, migrateModelPricing}, {13, migrateQuotaWindows},
						{14, migrateCredentials}, {15, migrateResponseHeaders},
						{16, migrateRequestErrorReason}, {17, migrateUpstreamResponseReports},
						{18, migrateRequestInfo}, {19, migrateExecutionMetadata},
						{20, func(tx *sql.Tx) error { return migrateQuotaReports(tx, nil) }},
						{21, migrateClientHeaders}, {22, migrateConfiguredProviders}, {23, migrateCredentialNotes},
					} {
						if version >= step.version {
							if err := step.apply(tx); err != nil {
								return err
							}
						}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if _, err := raw.Exec(fmt.Sprintf("PRAGMA user_version=%d;", version) + `
					INSERT INTO request_events(id,at,scope,failed,total_usd) VALUES
					(1,1,'s',0,2.5),(2,2,'s',1,0),(3,3,'s',0,0);
					INSERT INTO request_errors(request_event_id,status_code,body) VALUES(2,502,'preserved failure');`); err != nil {
					t.Fatal(err)
				}
				if version >= 13 {
					// Schemas 13 to 23 stored window amounts in USD as amount_usd.
					if _, err := raw.Exec(`INSERT INTO plans(position,id,name,windows_json)
						VALUES(0,'stored','Stored','[{"id":"w","name":"额度","period_seconds":3600,"amount_usd":2.5}]')`); err != nil {
						t.Fatal(err)
					}
				}
				if version >= 14 {
					if _, err := raw.Exec(`CREATE TRIGGER reject_update BEFORE UPDATE ON request_events BEGIN SELECT RAISE(ABORT,'history rewritten'); END;
						CREATE TRIGGER reject_delete BEFORE DELETE ON request_events BEGIN SELECT RAISE(ABORT,'history deleted'); END;`); err != nil {
						t.Fatal(err)
					}
					if _, err := raw.Exec(`INSERT INTO config_credentials(ref,provider,key_preview,disabled) VALUES('saved','codex','sk-dum…1234',1)`); err != nil {
						t.Fatal(err)
					}
				}

				if conflict {
					// Fail after adding the column, during index synchronization.
					if _, err := raw.Exec("DROP INDEX request_events_at; CREATE TABLE request_events_at(marker TEXT)"); err != nil {
						t.Fatal(err)
					}
				}
				var before, after string
				const schemaSQL = "SELECT group_concat(sql, char(10)) FROM (SELECT sql FROM sqlite_master WHERE sql IS NOT NULL ORDER BY name)"
				if err := raw.QueryRow(schemaSQL).Scan(&before); err != nil {
					t.Fatal(err)
				}
				database, err := Open(path, nil)
				if conflict {
					if err == nil {
						database.Close()
						t.Fatal("conflicting migration succeeded")
					}
					if err := raw.QueryRow(schemaSQL).Scan(&after); err != nil || before != after {
						t.Fatal("migration did not restore the entire schema", err)
					}
				} else {
					if err != nil {
						t.Fatal(err)
					}
					defer database.Close()
					var reports int
					if err := raw.QueryRow("SELECT count(*) FROM quota_reports").Scan(&reports); err != nil || reports != 0 {
						t.Fatal("historical quota must remain unreported", reports, err)
					}
					view, err := database.RequestEvents(billing.RequestEventQuery{}, time.Time{})
					if err != nil || view.Total != 3 || view.Statuses.Failed != 1 {
						t.Fatalf("migrated view = %+v, err = %v", view, err)
					}
					for _, entry := range view.Entries {
						if entry.RequestOrigin != (billing.RequestOrigin{}) || entry.Stream != nil {
							t.Fatalf("historical request metadata was invented: %+v", entry)
						}
					}
					if plan := mustLoad(t, database).State.FindPlan("stored"); version >= 13 &&
						(plan.Currency != billing.USD || len(plan.Windows) != 1 || plan.Windows[0].Amount != 2.5) {
						t.Fatalf("stored plan = %+v", plan)
					}
				}
				if version >= 14 {
					var provider, preview string
					var disabled bool
					if err := raw.QueryRow("SELECT provider,key_preview,disabled FROM config_credentials WHERE ref='saved'").Scan(&provider, &preview, &disabled); err != nil || provider != "codex" || preview != "sk-dum…1234" || !disabled {
						t.Fatal("credential snapshot lost", err)
					}
					if !conflict {
						var balance string
						if err := raw.QueryRow("SELECT balance_json FROM config_credentials WHERE ref='saved'").Scan(&balance); err != nil || balance != "null" {
							t.Fatal("migration invented a balance", balance, err)
						}
					}
				}

				var gotVersion, events, failures int
				var cost float64
				wantVersion := schemaVersion
				if conflict {
					wantVersion = version
				}
				if err := raw.QueryRow("PRAGMA user_version").Scan(&gotVersion); err != nil || gotVersion != wantVersion {
					t.Fatal("incorrect schema version", gotVersion, err)
				}
				costColumn := "total_cost"
				if conflict {
					costColumn = "total_usd"
				}
				if err := raw.QueryRow("SELECT count(*),sum(failed),sum("+costColumn+") FROM request_events").Scan(&events, &failures, &cost); err != nil || events != 3 || failures != 1 || cost != 2.5 {
					t.Fatal("history changed", events, failures, cost, err)
				}
				var body string
				if err := raw.QueryRow("SELECT body FROM request_errors WHERE request_event_id=2").Scan(&body); err != nil || body != "preserved failure" {
					t.Fatal("failure details changed", body, err)
				}
			})
		}
	}
}

func TestUpstreamResponseReportsMigration(t *testing.T) {
	for _, version := range []int{15, 16} {
		t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "legacy.db")
			raw, err := sql.Open("sqlite3", path)
			if err != nil {
				t.Fatal(err)
			}
			defer raw.Close()
			if _, err := raw.Exec(legacyPricingSchemaSQL); err != nil {
				t.Fatal(err)
			}
			fixture := &DB{db: raw}
			if err := fixture.transact(func(tx *sql.Tx) error {
				steps := []func(*sql.Tx) error{migrateModelPricing, migrateQuotaWindows, migrateCredentials, migrateResponseHeaders}
				if version >= 16 {
					steps = append(steps, migrateRequestErrorReason)
				}
				for _, step := range steps {
					if err := step(tx); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			legacy := fmt.Sprintf("PRAGMA user_version=%d;", version) + `
				INSERT INTO request_events(id,at,scope,service_tier,upstream_model,billing_model,failed,total_usd)
					VALUES(1,1,'s','priority','gpt-5.5','gpt-5.5',0,2.5),(2,2,'s','','','',1,0);`
			if version >= 16 {
				legacy += `INSERT INTO request_errors(request_event_id,status_code,error_type,body)
					VALUES(2,502,'upstream_error','preserved failure');`
			} else {
				legacy += `INSERT INTO request_errors(request_event_id,status_code,error_type,reason,body)
					VALUES(2,502,'upstream_error','HTTP 502','preserved failure');`
			}
			if _, err := raw.Exec(legacy); err != nil {
				t.Fatal(err)
			}
			database, err := Open(path, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer database.Close()
			view, err := database.RequestEvents(billing.RequestEventQuery{}, time.Time{})
			if err != nil || view.Total != 2 || view.Statuses.Failed != 1 {
				t.Fatalf("migrated view = %+v, err = %v", view, err)
			}
			if entry := view.Entries[1]; entry.ServiceTier != "priority" || entry.ResponseServiceTier != "" ||
				entry.UpstreamModel != "gpt-5.5" || entry.ResponseModel != "" || entry.Cost.Total != 2.5 {
				t.Fatalf("migrated entry = %+v", entry)
			}
			if entry := view.Entries[0]; !entry.Failed || entry.ErrorBody != "preserved failure" {
				t.Fatalf("migrated failure = %+v", entry)
			}
		})
	}
}

func TestRequestErrorReasonMigration(t *testing.T) {
	for _, version := range []int{14, 15} {
		t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "legacy.db")
			raw, err := sql.Open("sqlite3", path)
			if err != nil {
				t.Fatal(err)
			}
			defer raw.Close()
			if _, err := raw.Exec(legacyPricingSchemaSQL); err != nil {
				t.Fatal(err)
			}
			fixture := &DB{db: raw}
			if err := fixture.transact(func(tx *sql.Tx) error {
				for _, step := range []func(*sql.Tx) error{migrateModelPricing, migrateQuotaWindows, migrateCredentials} {
					if err := step(tx); err != nil {
						return err
					}
				}
				if version >= 15 {
					return migrateResponseHeaders(tx)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := raw.Exec(fmt.Sprintf("PRAGMA user_version=%d;", version) + `
				INSERT INTO request_events(id,at,scope,failed,total_usd) VALUES(1,1,'s',1,0);
				INSERT INTO request_errors(request_event_id,status_code,error_type,reason,body)
					VALUES(1,502,'upstream_error','HTTP 502','{"error":"preserved"}');`); err != nil {
				t.Fatal(err)
			}
			database, err := Open(path, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer database.Close()
			var dropped int
			if err := raw.QueryRow("SELECT count(*) FROM pragma_table_info('request_errors') WHERE name='reason'").
				Scan(&dropped); err != nil || dropped != 0 {
				t.Fatal("the reason column survived the migration", dropped, err)
			}
			var status int
			var errorType, body string
			if err := raw.QueryRow("SELECT status_code, error_type, body FROM request_errors WHERE request_event_id=1").
				Scan(&status, &errorType, &body); err != nil ||
				status != 502 || errorType != "upstream_error" || body != `{"error":"preserved"}` {
				t.Fatal("failed event details were lost", status, errorType, body, err)
			}
		})
	}
}

func downgradeToV19(t *testing.T, d *DB) {
	t.Helper()
	dropTokenDetailColumns(t, d.db)
	if _, err := d.db.Exec(`
		DROP INDEX request_events_auth_usage;
		DROP INDEX config_credentials_auth_index;
		ALTER TABLE request_events DROP COLUMN currency;
		ALTER TABLE request_events RENAME COLUMN total_cost TO total_usd;
		ALTER TABLE request_events RENAME COLUMN uncached_input_cost TO uncached_input_usd;
		ALTER TABLE request_events RENAME COLUMN cache_read_cost TO cache_read_usd;
		ALTER TABLE request_events RENAME COLUMN cache_write_cost TO cache_write_usd;
		ALTER TABLE request_events RENAME COLUMN output_cost TO output_usd;
		ALTER TABLE prices DROP COLUMN currency;
		ALTER TABLE plans DROP COLUMN currency;
		ALTER TABLE plans DROP COLUMN shared_quota;
		ALTER TABLE plans DROP COLUMN cycles_json;
		ALTER TABLE config_credentials DROP COLUMN auth_index;
		ALTER TABLE config_credentials DROP COLUMN type;
		ALTER TABLE config_credentials DROP COLUMN name;
		ALTER TABLE config_credentials DROP COLUMN base_url;
		ALTER TABLE config_credentials DROP COLUMN priority;
		ALTER TABLE config_credentials DROP COLUMN weight;
		ALTER TABLE config_credentials DROP COLUMN balance_json;
		ALTER TABLE config_credentials DROP COLUMN config_ref;
		ALTER TABLE config_credentials DROP COLUMN note;
		DROP TABLE quota_report_windows; DROP TABLE quota_reports; DROP TABLE quota_queries; DROP TABLE credential_test_models;
		ALTER TABLE request_events DROP COLUMN user_agent;
		ALTER TABLE request_events DROP COLUMN x_forwarded_for;
		ALTER TABLE request_events DROP COLUMN effective_service_tier;
		ALTER TABLE request_events ADD COLUMN response_headers_json TEXT NOT NULL DEFAULT '{}';
		PRAGMA user_version = 19;`); err != nil {
		t.Fatal(err)
	}
}

func TestV18ExecutionMetadataMigrationPreservesAllEvents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v18.db")
	database := openDatabase(t, path)
	normal := requestEvent("scope", eventStart)
	normal.Execution = &billing.ExecutionMetadata{RequestID: "execution"}
	zero := billing.RequestEvent{At: eventStart.Add(2 * time.Second), Scope: "scope"}
	failed := billing.RequestEvent{At: eventStart.Add(time.Second), Scope: "scope", Failed: true}
	mustSave(t, database, billing.NewState(), billing.Changes{NormalRequestEvents: []billing.RequestEvent{normal, zero}, RequestErrorEvents: []billing.RequestErrorEvent{{Event: failed, Error: billing.RequestError{StatusCode: 502, Body: "preserved failure"}}}})
	downgradeToV19(t, database)
	if _, err := database.db.Exec("DROP INDEX request_events_request_id; ALTER TABLE request_events DROP COLUMN execution_json; PRAGMA user_version=18;"); err != nil {
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	database = openDatabase(t, path)
	view := mustQueryRequestEvents(t, database, billing.RequestEventQuery{})
	if len(view.Entries) != 3 || view.Statuses.Failed != 1 || view.Entries[1].ErrorBody != "preserved failure" || view.Entries[2].Cost.Total != normal.Cost.Total || view.Entries[0].Cost.Total != 0 {
		t.Fatalf("history changed: %+v", view)
	}
	for _, entry := range view.Entries {
		if entry.Execution != nil || entry.EffectiveServiceTier != nil {
			t.Fatal("invented historical metadata")
		}
	}
	metadata := &billing.ExecutionMetadata{RequestID: "new-execution", TraceID: "trace", SessionID: "session", IsNativeKey: new(bool)}
	normal.Execution = metadata
	mustSave(t, database, billing.NewState(), billing.Changes{NormalRequestEvents: []billing.RequestEvent{normal}})
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	database = openDatabase(t, path)
	view = mustQueryRequestEvents(t, database, billing.RequestEventQuery{})
	found := false
	for _, entry := range view.Entries {
		if entry.Execution != nil && entry.Execution.RequestID == metadata.RequestID {
			found = true
		}
	}
	if !found {
		t.Fatal("execution metadata lost after reopening")
	}
}

func dropAudioTokenDetailColumns(t *testing.T, db *sql.DB) {
	t.Helper()
	for table, columns := range map[string][]string{
		"prices":         {"audio_input_per_1m", "audio_cache_read_per_1m", "audio_output_per_1m"},
		"request_events": {"audio_input_tokens", "audio_cache_read_tokens", "audio_output_tokens", "audio_input_cost", "audio_cache_read_cost", "audio_output_cost", "applied_audio_input_per_1m", "applied_audio_cache_read_per_1m", "applied_audio_output_per_1m"},
	} {
		for _, column := range columns {
			if _, err := db.Exec("ALTER TABLE " + table + " DROP COLUMN " + column); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func dropTokenDetailColumns(t *testing.T, db *sql.DB) {
	t.Helper()
	dropAudioTokenDetailColumns(t, db)
	for table, columns := range map[string][]string{
		"prices":         {"image_input_per_1m", "image_cache_read_per_1m", "image_output_per_1m"},
		"request_events": {"cache_write_5m_tokens", "cache_write_1h_tokens", "image_input_tokens", "image_cache_read_tokens", "image_output_tokens", "cache_write_1h_cost", "image_input_cost", "image_cache_read_cost", "image_output_cost", "applied_cache_write_1h_per_1m", "applied_image_input_per_1m", "applied_image_cache_read_per_1m", "applied_image_output_per_1m"},
	} {
		for _, column := range columns {
			if _, err := db.Exec("ALTER TABLE " + table + " DROP COLUMN " + column); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestV29TokenDetailMigrationPreservesRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v29.db")
	database := openDatabase(t, path)
	events := []billing.RequestEvent{requestEvent("scope", eventStart), {At: eventStart, Scope: "scope"}, {At: eventStart, Scope: "scope", Failed: true}}
	mustSave(t, database, billing.NewState(), billing.Changes{NormalRequestEvents: events})
	if err := database.UpsertPrice(billing.CustomPrice{ModelID: "dummy", Currency: billing.USD, PriceRates: billing.PriceRates{InputPer1M: 5}}); err != nil {
		t.Fatal(err)
	}
	before := mustQueryRequestEvents(t, database, billing.RequestEventQuery{})
	dropTokenDetailColumns(t, database.db)
	if _, err := database.db.Exec(`PRAGMA user_version=29;
 CREATE TRIGGER preserve_event_rows BEFORE UPDATE ON request_events BEGIN SELECT RAISE(ABORT,'event rewritten'); END;
 CREATE TRIGGER preserve_price_rows BEFORE UPDATE ON prices BEGIN SELECT RAISE(ABORT,'price rewritten'); END;`); err != nil {
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	migrated := openDatabase(t, path)
	defer migrated.Close()
	after := mustQueryRequestEvents(t, migrated, billing.RequestEventQuery{})
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("history changed: before=%+v after=%+v", before, after)
	}
	if p := mustLoad(t, migrated).State.Prices["dummy"]; p.InputPer1M != 5 ||
		p.ImageInputPer1M != nil || p.ImageCacheReadPer1M != nil || p.ImageOutputPer1M != nil ||
		p.AudioInputPer1M != nil || p.AudioCacheReadPer1M != nil || p.AudioOutputPer1M != nil {
		t.Fatalf("price changed: %+v", p)
	}
}

func TestV30AudioTokenMigrationPreservesRowsInvalidatesReferenceCacheAndRollsBack(t *testing.T) {
	rawCatalog, err := os.ReadFile("../billing/testdata/models_dev_prices.json")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	path := filepath.Join(t.TempDir(), "v30.db")
	open := func(path string) (billing.Repository, error) { return Open(path, nil) }
	cfg := billing.DefaultConfig()
	cfg.StateFile = path

	seedStore := billing.NewStore(open, func(context.Context) ([]byte, error) { return rawCatalog, nil })
	if err := seedStore.Configure(cfg); err != nil {
		t.Fatal(err)
	}
	seededMeta, err := seedStore.EnsureReferencePrices()
	if err != nil || !seededMeta.Usable || seededMeta.ContentHash == "" {
		t.Fatalf("seeded reference metadata = %+v, err = %v", seededMeta, err)
	}
	seedStore.Close()

	database, err := Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	imgIn, imgRead, imgOut := int64(40), int64(20), int64(10)
	normal := requestEvent("scope", now)
	normal.Cost.ImageInputTokens, normal.Cost.ImageCacheReadTokens, normal.Cost.ImageOutputTokens = &imgIn, &imgRead, &imgOut
	normal.Cost.ImageInput, normal.Cost.ImageCacheRead, normal.Cost.ImageOutput = .00032, .00004, .00032
	normal.Cost.AppliedImageInputPer1M, normal.Cost.AppliedImageCacheReadPer1M, normal.Cost.AppliedImageOutputPer1M = 8, 2, 32
	mustSave(t, database, billing.NewState(), billing.Changes{
		NormalRequestEvents: []billing.RequestEvent{normal, {At: now.Add(time.Second), Scope: "scope"}},
		RequestErrorEvents: []billing.RequestErrorEvent{{
			Event: billing.RequestEvent{At: now.Add(2 * time.Second), Scope: "scope"},
			Error: billing.RequestError{StatusCode: 502, ErrorType: "upstream_error", Body: "preserved failure"},
		}},
	})
	if err := database.UpsertPrice(billing.CustomPrice{
		ModelID: "dummy", Currency: billing.USD,
		PriceRates: billing.PriceRates{InputPer1M: 5, ImageInputPer1M: price(8), ImageCacheReadPer1M: price(0), ImageOutputPer1M: price(32)},
	}); err != nil {
		t.Fatal(err)
	}
	beforeEvents, err := database.RequestEvents(billing.RequestEventQuery{}, time.Time{})
	if err != nil || len(beforeEvents.Entries) != 3 {
		t.Fatalf("before events = %+v, err = %v", beforeEvents, err)
	}
	beforeErrors, err := database.RequestErrors(billing.RequestErrorQuery{}, time.Time{})
	if err != nil || len(beforeErrors.Entries) != 1 {
		t.Fatalf("before errors = %+v, err = %v", beforeErrors, err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}

	raw, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	dropAudioTokenDetailColumns(t, raw)
	if _, err := raw.Exec(`PRAGMA user_version = 30;
		CREATE TRIGGER reject_metadata_update BEFORE UPDATE ON reference_prices_metadata
		BEGIN SELECT RAISE(ABORT, 'simulated failure'); END;`); err != nil {
		t.Fatal(err)
	}
	if failedOpen, err := Open(path, nil); err == nil {
		failedOpen.Close()
		t.Fatal("v30 migration succeeded despite metadata update failure")
	}
	var version, audioCols int
	var storedHash string
	if err := raw.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 30 {
		t.Fatalf("version after rollback = %d, err = %v, want 30", version, err)
	}
	if err := raw.QueryRow(`SELECT
		(SELECT count(*) FROM pragma_table_info('prices') WHERE name LIKE 'audio_%') +
		(SELECT count(*) FROM pragma_table_info('request_events') WHERE name LIKE '%audio_%')`).Scan(&audioCols); err != nil || audioCols != 0 {
		t.Fatalf("audio columns after rollback = %d, err = %v", audioCols, err)
	}
	if err := raw.QueryRow("SELECT content_hash FROM reference_prices_metadata WHERE id = 1").Scan(&storedHash); err != nil || storedHash != seededMeta.ContentHash {
		t.Fatalf("content_hash after rollback = %q, err = %v", storedHash, err)
	}
	if _, err := raw.Exec(`DROP TRIGGER reject_metadata_update;
		CREATE TRIGGER preserve_event_rows BEFORE UPDATE ON request_events BEGIN SELECT RAISE(ABORT, 'event rewritten'); END;
		CREATE TRIGGER preserve_price_rows BEFORE UPDATE ON prices BEGIN SELECT RAISE(ABORT, 'price rewritten'); END;`); err != nil {
		t.Fatal(err)
	}

	var downloads int
	failDownload := true
	migrated := billing.NewStore(open, func(context.Context) ([]byte, error) {
		downloads++
		if failDownload {
			return nil, fmt.Errorf("network unavailable")
		}
		return rawCatalog, nil
	})
	defer migrated.Close()
	if err := migrated.Configure(cfg); err != nil {
		t.Fatal(err)
	}
	if meta := migrated.ReferencePriceMetadata(); !meta.Usable || meta.ContentHash != "" || downloads != 0 {
		t.Fatalf("migrated reference metadata = %+v, downloads = %d", meta, downloads)
	}
	// A failed sync must not block price resolution or invalidate stored reference prices.
	if resolved, _, err := migrated.ResolveModelPrice("gpt-4o", "", true); err != nil || resolved.Source != billing.PriceSourceReference || downloads != 1 {
		t.Fatalf("reference price during outage = %+v, downloads = %d, err = %v", resolved, downloads, err)
	}
	// Identical catalog content must be reparsed once downloads succeed.
	failDownload = false
	if refreshed, err := migrated.RefreshReferencePrices(); err != nil || !refreshed.Changed || !refreshed.Metadata.Usable ||
		refreshed.Metadata.Version != seededMeta.Version+1 || refreshed.Metadata.ContentHash != seededMeta.ContentHash {
		t.Fatalf("recovery refresh = %+v, err = %v", refreshed, err)
	}
	migrated.Close()

	db := openDatabase(t, path)
	assertMigratedSchema(t, db)
	afterEvents, err := db.RequestEvents(billing.RequestEventQuery{}, time.Time{})
	if err != nil || !reflect.DeepEqual(beforeEvents, afterEvents) {
		t.Fatalf("migrated events changed: before=%+v after=%+v err=%v", beforeEvents, afterEvents, err)
	}
	afterErrors, err := db.RequestErrors(billing.RequestErrorQuery{}, time.Time{})
	if err != nil || !reflect.DeepEqual(beforeErrors, afterErrors) {
		t.Fatalf("migrated errors changed: before=%+v after=%+v err=%v", beforeErrors, afterErrors, err)
	}
	if p := mustLoad(t, db).State.Prices["dummy"]; p.InputPer1M != 5 ||
		p.ImageInputPer1M == nil || *p.ImageInputPer1M != 8 || p.ImageCacheReadPer1M == nil || *p.ImageCacheReadPer1M != 0 ||
		p.ImageOutputPer1M == nil || *p.ImageOutputPer1M != 32 ||
		p.AudioInputPer1M != nil || p.AudioCacheReadPer1M != nil || p.AudioOutputPer1M != nil {
		t.Fatalf("migrated price = %+v", p)
	}
}
