package main

import (
	"database/sql"
	"encoding/json"
	"log"
	"net/http"
	"time"
)

// Tracking how good the AI's suggestions are.
//
// Every time the AI answers for a transaction, its answer (category, confidence, reason, model) is
// kept in ai_suggestions, the latest one per transaction. Every time you choose a category by hand
// (on the Transactions page or through the Telegram bot) a row goes into cat_log with the category
// you chose, a snapshot of the AI's answer for that transaction if it was asked, and what the
// app's own categoriser had before you chose. The AI accuracy page (/ai) compares the two, overall
// and by the confidence the AI gave.
//
// If you choose again for the same transaction, the older rows are marked superseded so only your
// final answer counts.

// recordAISuggestion keeps the AI's answer for a transaction.
func (a *app) recordAISuggestion(txnID string, ans llmAnswer) {
	if txnID == "" || ans.Category == "" {
		return
	}
	c := a.llmConfig()
	_, err := a.db.Exec(`INSERT INTO ai_suggestions(txn_id,at,category,confidence,reason,provider,model,searched)
		VALUES(?,?,?,?,?,?,?,?)
		ON CONFLICT(txn_id) DO UPDATE SET at=excluded.at, category=excluded.category, confidence=excluded.confidence,
			reason=excluded.reason, provider=excluded.provider, model=excluded.model, searched=excluded.searched`,
		txnID, time.Now().UTC().Format(time.RFC3339), ans.Category, ans.Confidence, ans.Reason, c.Provider, c.Model, ans.Searched)
	if err != nil {
		log.Println("record ai suggestion:", err)
	}
}

// catBefore is a transaction's category just before you chose one by hand.
type catBefore struct {
	ok                  bool
	date, name, account string
	amount              float64
	category, source    string
	confidence          int
	manual              bool
}

func (a *app) categoryBefore(txnID string) (b catBefore) {
	err := a.db.QueryRow(`SELECT t.date, t.name, t.amount, t.category, t.cat_source, t.confidence, t.manual,
		COALESCE(i.institution||' · ','')||COALESCE(ac.name,'')
		FROM transactions t LEFT JOIN accounts ac ON ac.plaid_account_id=t.account_id LEFT JOIN items i ON i.id=ac.item_id
		WHERE t.plaid_txn_id=?`, txnID).
		Scan(&b.date, &b.name, &b.amount, &b.category, &b.source, &b.confidence, &b.manual, &b.account)
	b.ok = err == nil
	return
}

// logManualCategory records a category you chose by hand, with the AI's answer for the transaction
// (if it was asked). channel is "web" or "telegram".
func (a *app) logManualCategory(txnID, chosen, channel string, before catBefore) {
	if !before.ok {
		return
	}
	var ai struct {
		cat, reason, provider, model, searched, at string
		conf                                       int
	}
	err := a.db.QueryRow(`SELECT category, confidence, reason, provider, model, searched, at FROM ai_suggestions WHERE txn_id=?`, txnID).
		Scan(&ai.cat, &ai.conf, &ai.reason, &ai.provider, &ai.model, &ai.searched, &ai.at)
	if err != nil && err != sql.ErrNoRows {
		log.Println("cat log:", err)
	}
	prevCat, prevSrc, prevConf := before.category, before.source, before.confidence
	if before.manual { // a change of mind: the app's own guess isn't known any more
		var last struct {
			cat, src string
			conf     int
		}
		if a.db.QueryRow(`SELECT prev_category, prev_source, prev_confidence FROM cat_log WHERE txn_id=? ORDER BY id DESC LIMIT 1`, txnID).
			Scan(&last.cat, &last.src, &last.conf) == nil {
			prevCat, prevSrc, prevConf = last.cat, last.src, last.conf
		} else {
			prevCat, prevSrc, prevConf = "", "", 0
		}
	}
	tx, err := a.db.Begin()
	if err != nil {
		log.Println("cat log:", err)
		return
	}
	defer tx.Rollback()
	tx.Exec(`UPDATE cat_log SET superseded=1 WHERE txn_id=?`, txnID)
	if _, err := tx.Exec(`INSERT INTO cat_log(at,channel,txn_id,txn_date,name,amount,account,prev_category,prev_source,prev_confidence,
			ai_category,ai_confidence,ai_reason,ai_provider,ai_model,ai_searched,ai_at,chosen)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		time.Now().UTC().Format(time.RFC3339), channel, txnID, before.date, before.name, before.amount, before.account,
		prevCat, prevSrc, prevConf, ai.cat, ai.conf, ai.reason, ai.provider, ai.model, ai.searched, ai.at, chosen); err != nil {
		log.Println("cat log:", err)
		return
	}
	if err := tx.Commit(); err != nil {
		log.Println("cat log:", err)
	}
}

// ---- the AI accuracy page ----------------------------------------------------------

func (a *app) aiPage(w http.ResponseWriter, r *http.Request) {
	a.tpl.ExecuteTemplate(w, "ai.html", map[string]any{"Enabled": a.llmEnabled()})
}

// apiAILog returns every logged choice in a compact form; the page filters, charts and
// summarises in the browser.
func (a *app) apiAILog(w http.ResponseWriter, r *http.Request) {
	rows, err := a.db.Query(`SELECT id, at, channel, txn_id, txn_date, name, amount, account, prev_category, prev_source,
		prev_confidence, ai_category, ai_confidence, ai_reason, ai_provider, ai_model, ai_searched, ai_at, chosen, superseded
		FROM cat_log ORDER BY id LIMIT 100000`)
	if err != nil {
		fail(w, err, 500)
		return
	}
	defer rows.Close()
	type row struct {
		ID         int64   `json:"id"`
		At         string  `json:"at"`
		Channel    string  `json:"channel"`
		TxnID      string  `json:"txn"`
		Date       string  `json:"date"`
		Name       string  `json:"name"`
		Amount     float64 `json:"amount"`
		Account    string  `json:"account"`
		PrevCat    string  `json:"prevCat"`
		PrevSrc    string  `json:"prevSrc"`
		PrevConf   int     `json:"prevConf"`
		AICat      string  `json:"aiCat"`
		AIConf     int     `json:"aiConf"`
		AIReason   string  `json:"aiReason"`
		AIProvider string  `json:"aiProvider"`
		AIModel    string  `json:"aiModel"`
		AISearched string  `json:"aiSearched"`
		AIAt       string  `json:"aiAt"`
		Chosen     string  `json:"chosen"`
		Superseded bool    `json:"superseded"`
	}
	out := make([]row, 0, 256)
	for rows.Next() {
		var x row
		if err := rows.Scan(&x.ID, &x.At, &x.Channel, &x.TxnID, &x.Date, &x.Name, &x.Amount, &x.Account, &x.PrevCat, &x.PrevSrc,
			&x.PrevConf, &x.AICat, &x.AIConf, &x.AIReason, &x.AIProvider, &x.AIModel, &x.AISearched, &x.AIAt, &x.Chosen, &x.Superseded); err != nil {
			fail(w, err, 500)
			return
		}
		out = append(out, x)
	}
	cats := make([]apiCategory, 0, len(taxonomy))
	for _, c := range taxonomy {
		cats = append(cats, apiCategory{c.Name, c.Group})
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"rows": out, "categories": cats})
}
