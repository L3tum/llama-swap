package sqlite

import (
	"context"
	"io/fs"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/store"
	"github.com/pressly/goose/v3"
)

// TestActivity_MigrationUpgradePreservesExistingRows upgrades a database that
// sat at schema level 9 with data through the fork's migrations 00010
// (speed_approx) and 00011 (remote_ip, user_agent), and checks that existing
// rows keep their values while the new columns take their migration defaults.
// Fresh installs never hit this path: only a pre-fork database with rows does,
// so a broken migration (for example a NOT NULL column without a default on
// a table that already has rows) would go unnoticed without this test.
func TestActivity_MigrationUpgradePreservesExistingRows(t *testing.T) {
	ctx := context.Background()

	st, err := New("", "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	migrations, err := fs.Sub(migrationFS, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	provider, err := goose.NewProvider(goose.DialectSQLite3, st.db.write, migrations)
	if err != nil {
		t.Fatal(err)
	}

	// New("", "") applied 00001..00011 to the empty database. Rolling the
	// two fork migrations back leaves exactly the pre-fork schema level 9
	// behind, the state a database written by the upstream had.
	if _, err := provider.DownTo(ctx, 9); err != nil {
		t.Fatalf("down to 9: %v", err)
	}

	// A realistic row written while the database was at schema level 9:
	// only schema-9 columns are listed, so every listed value is one the
	// upgrade must preserve rather than a migration default.
	_, err = st.db.write.ExecContext(ctx, `
		INSERT INTO activity (
			ts_created, model_id, req_path, resp_content_type, resp_status_code,
			cache_tokens, draft_tokens, draft_acc_tokens, input_tokens, output_tokens,
			prompt_per_second, tokens_per_second, duration_ms, error_msg, metadata_json,
			src, task, route, peer_id, reasoning_tokens,
			capture_id, draft_rounds, prompt_ms, decode_ms, queue_ms, cache_restore_ms
		) VALUES (
			1700000000, 'm', '/v1/chat/completions', 'application/json', 200,
			0, 0, 0, 1000, 500,
			500.0, 25.0, 2000, '', '',
			'ip:1.2.3.4', 'chat', 'local', '', -1,
			'', -1, -1, -1, -1, -1
		)`)
	if err != nil {
		t.Fatalf("insert schema-9 row: %v", err)
	}

	// Apply the fork's new migrations on top of the data.
	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("up: %v", err)
	}

	page, err := st.Activity().List(ctx, store.ActivityQuery{Limit: 10, Page: 1})
	if err != nil || len(page.Data) != 1 {
		t.Fatalf("list = %+v, %v", page, err)
	}
	e := page.Data[0]

	// The pre-fork row survived the upgrade with its values intact.
	if e.Timestamp.Unix() != 1700000000 {
		t.Errorf("timestamp = %v, want unix 1700000000", e.Timestamp)
	}
	if e.Model != "m" || e.ReqPath != "/v1/chat/completions" || e.RespContentType != "application/json" ||
		e.RespStatusCode != 200 || e.Src != "ip:1.2.3.4" || e.Task != "chat" || e.Route != "local" {
		t.Errorf("row identity = %+v", e)
	}
	if e.Tokens.InputTokens != 1000 || e.Tokens.OutputTokens != 500 ||
		e.Tokens.PromptPerSecond != 500 || e.Tokens.TokensPerSecond != 25 || e.DurationMs != 2000 {
		t.Errorf("row metrics = %+v, duration = %d", e.Tokens, e.DurationMs)
	}

	// The new columns carry their migration defaults on the old row.
	if e.Tokens.SpeedApprox {
		t.Error("speed_approx = true on the pre-fork row, want the migration default false")
	}
	if e.RemoteIP != "" {
		t.Errorf("remote_ip = %q on the pre-fork row, want the migration default \"\"", e.RemoteIP)
	}
	if e.UserAgent != "" {
		t.Errorf("user_agent = %q on the pre-fork row, want the migration default \"\"", e.UserAgent)
	}
}
