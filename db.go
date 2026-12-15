package main

import (
	"database/sql"

	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS items (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	plaid_item_id TEXT UNIQUE NOT NULL,
	access_token TEXT NOT NULL,          -- AES-GCM encrypted
	institution TEXT NOT NULL,
	cursor TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS accounts (
	plaid_account_id TEXT PRIMARY KEY,
	item_id INTEGER REFERENCES items(id) ON DELETE CASCADE,  -- NULL = manual/CSV account
	name TEXT NOT NULL,
	mask TEXT NOT NULL DEFAULT '',
	type TEXT NOT NULL DEFAULT '',
	is_card INTEGER NOT NULL DEFAULT 0   -- 1 = credit card: its repayments are ignored (see cards.go)
);
CREATE TABLE IF NOT EXISTS transactions (
	plaid_txn_id TEXT PRIMARY KEY,
	account_id TEXT NOT NULL REFERENCES accounts(plaid_account_id) ON DELETE CASCADE,
	date TEXT NOT NULL,
	name TEXT NOT NULL,
	merchant TEXT NOT NULL DEFAULT '',
	amount REAL NOT NULL,                -- Plaid sign: positive = money out
	plaid_category TEXT NOT NULL DEFAULT '',
	category TEXT NOT NULL DEFAULT 'Uncategorized',
	manual INTEGER NOT NULL DEFAULT 0,   -- 1 = user override, never auto-recategorized
	cat_source TEXT NOT NULL DEFAULT '', -- rule | builtin | learned | lookup | hint | fuzzy | history | cue | manual | '' (unmatched)
	confidence INTEGER NOT NULL DEFAULT 0, -- 0-100; 100 = set by you
	edited_seq INTEGER NOT NULL DEFAULT 0, -- order of manual edits: the most recent edit wins when examples disagree
	ignored INTEGER NOT NULL DEFAULT 0,    -- 1 = left out of every analysis (credit card repayments)
	ignore_override INTEGER NOT NULL DEFAULT 0, -- 1 = always ignore, -1 = always count, 0 = automatic
	reimb INTEGER NOT NULL DEFAULT 0,          -- 1 = a repayment from another person: its category is the spending it offsets
	reimb_override INTEGER NOT NULL DEFAULT 0  -- 1 = flagged by you, -1 = not a repayment (you said so), 0 = automatic
);
CREATE INDEX IF NOT EXISTS idx_txn_date ON transactions(date DESC);
CREATE TABLE IF NOT EXISTS csv_profiles (
	signature TEXT PRIMARY KEY,         -- hash of the CSV header row
	mapping TEXT NOT NULL,
	account_id TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS suggestion_cache (
	key TEXT PRIMARY KEY,                -- cleaned merchant name searched online
	json TEXT NOT NULL DEFAULT '[]',
	at TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS merchant_cache (
	key TEXT PRIMARY KEY,                -- cleaned merchant name
	category TEXT NOT NULL DEFAULT '',    -- empty = looked up, nothing found
	source TEXT NOT NULL DEFAULT '',
	detail TEXT NOT NULL DEFAULT '',
	looked_up_at TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS mortgage_rates (
	brand TEXT NOT NULL,
	product_id TEXT NOT NULL,
	product TEXT NOT NULL,
	rate_type TEXT NOT NULL,             -- VARIABLE | FIXED
	rate REAL NOT NULL,                  -- percent p.a., e.g. 6.19
	comparison REAL NOT NULL DEFAULT 0,
	fixed_months INTEGER NOT NULL DEFAULT 0,
	repayment TEXT NOT NULL DEFAULT '',
	purpose TEXT NOT NULL DEFAULT '',
	lvr_min REAL, lvr_max REAL,
	url TEXT NOT NULL DEFAULT '',
	special INTEGER NOT NULL DEFAULT 0,
	fetched_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_rates_rate ON mortgage_rates(rate);
CREATE TABLE IF NOT EXISTS settings (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL                  -- secrets are stored AES-GCM encrypted
);
CREATE TABLE IF NOT EXISTS telegram_asked (
	key TEXT PRIMARY KEY,                -- cleaned merchant name the bot asked about
	asked_at TEXT NOT NULL,
	outcome TEXT NOT NULL DEFAULT ''     -- '' = waiting for a reply | skipped | <category chosen>
);
CREATE TABLE IF NOT EXISTS ai_suggestions (
	txn_id TEXT PRIMARY KEY,             -- the latest AI answer for each transaction (see aitrack.go)
	at TEXT NOT NULL,
	category TEXT NOT NULL,
	confidence INTEGER NOT NULL DEFAULT 0,
	reason TEXT NOT NULL DEFAULT '',
	provider TEXT NOT NULL DEFAULT '',
	model TEXT NOT NULL DEFAULT '',
	searched TEXT NOT NULL DEFAULT ''    -- how the web was searched; '' = not searched
);
CREATE TABLE IF NOT EXISTS cat_log (
	id INTEGER PRIMARY KEY AUTOINCREMENT, -- one row per category you chose by hand (see aitrack.go)
	at TEXT NOT NULL,
	channel TEXT NOT NULL DEFAULT '',     -- web | telegram
	txn_id TEXT NOT NULL,
	txn_date TEXT NOT NULL DEFAULT '',
	name TEXT NOT NULL DEFAULT '',
	amount REAL NOT NULL DEFAULT 0,
	account TEXT NOT NULL DEFAULT '',
	prev_category TEXT NOT NULL DEFAULT '', -- what the app's own categoriser had before you chose
	prev_source TEXT NOT NULL DEFAULT '',
	prev_confidence INTEGER NOT NULL DEFAULT 0,
	ai_category TEXT NOT NULL DEFAULT '',   -- '' = the AI wasn't asked about this transaction
	ai_confidence INTEGER NOT NULL DEFAULT 0,
	ai_reason TEXT NOT NULL DEFAULT '',
	ai_provider TEXT NOT NULL DEFAULT '',
	ai_model TEXT NOT NULL DEFAULT '',
	ai_searched TEXT NOT NULL DEFAULT '',
	ai_at TEXT NOT NULL DEFAULT '',
	chosen TEXT NOT NULL,                 -- the category you picked
	superseded INTEGER NOT NULL DEFAULT 0 -- 1 = you later chose again for the same transaction
);
CREATE INDEX IF NOT EXISTS idx_cat_log_txn ON cat_log(txn_id);
CREATE TABLE IF NOT EXISTS rules (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	pattern TEXT NOT NULL,               -- case-insensitive substring of name/merchant
	category TEXT NOT NULL
);
`

func openDB(path string) (*sql.DB, error) {
	// WAL: a commit appends to the log instead of rewriting pages through a rollback journal, and
	// readers never wait on a writer. synchronous=NORMAL then syncs at checkpoints, not every commit
	// (a power cut can lose the last few commits but never corrupts the file). The log is trimmed
	// back to 32 MB after each checkpoint.
	db, err := sql.Open("sqlite", path+"?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)"+
		"&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=journal_size_limit(33554432)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err = db.Exec(schema); err != nil {
		return nil, err
	}
	// Upgrade databases created before cat_source existed (error = column already there).
	db.Exec(`ALTER TABLE transactions ADD COLUMN cat_source TEXT NOT NULL DEFAULT ''`)
	db.Exec(`ALTER TABLE transactions ADD COLUMN confidence INTEGER NOT NULL DEFAULT 0`)
	db.Exec(`ALTER TABLE transactions ADD COLUMN edited_seq INTEGER NOT NULL DEFAULT 0`)
	db.Exec(`ALTER TABLE transactions ADD COLUMN ignored INTEGER NOT NULL DEFAULT 0`)
	db.Exec(`ALTER TABLE transactions ADD COLUMN ignore_override INTEGER NOT NULL DEFAULT 0`)
	db.Exec(`ALTER TABLE transactions ADD COLUMN reimb INTEGER NOT NULL DEFAULT 0`)
	db.Exec(`ALTER TABLE transactions ADD COLUMN reimb_override INTEGER NOT NULL DEFAULT 0`)
	db.Exec(`ALTER TABLE transactions ADD COLUMN flipped INTEGER NOT NULL DEFAULT 0`) // 1 = the user reversed debit/credit
	db.Exec(`ALTER TABLE accounts ADD COLUMN is_card INTEGER NOT NULL DEFAULT 0`)
	// Indexes on columns that older databases only gain from the ALTERs above.
	//  - edited_seq: every manual edit takes MAX(edited_seq)+1, which otherwise scans the whole table.
	//  - account_id, date: the import duplicate check and the per-account views.
	//  - ignored rows: the "ignored" counts; the partial index only holds the (few) ignored rows.
	db.Exec(`CREATE INDEX IF NOT EXISTS idx_txn_edited ON transactions(edited_seq)`)
	db.Exec(`CREATE INDEX IF NOT EXISTS idx_txn_account_date ON transactions(account_id, date)`)
	db.Exec(`CREATE INDEX IF NOT EXISTS idx_txn_ignored ON transactions(account_id) WHERE ignored=1`)
	db.Exec(`UPDATE transactions SET confidence=100, cat_source='manual' WHERE manual=1 AND confidence<100`)
	return db, nil
}
