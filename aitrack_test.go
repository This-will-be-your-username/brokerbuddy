package main

import (
	"context"
	"encoding/json"
	"io"
	"net/url"
	"strings"
	"testing"
)

func TestAITrackingLogsSuggestionAndChoice(t *testing.T) {
	a := testApp(t)
	a.db.Exec(`INSERT INTO accounts(plaid_account_id,name) VALUES('acct','Everyday')`)
	addTxn(t, a, "t1", "2026-03-01", "WOOLWORTHS 1234", 82.4, "Shopping", 40, false, "fuzzy")
	addTxn(t, a, "t2", "2026-03-02", "MYSTERY MART", 12, "Uncategorized", 0, false, "")

	_, srv := newFakeLLM(t, `{"category":"Groceries","confidence":85,"reason":"Supermarket chain."}`)
	a.setSetting(llmProviderKey, "anthropic")
	a.setSetting(llmBaseURLKey, srv.URL)
	a.setSecret(llmAPIKeyKey, "sk-ant-test")
	if _, err := a.llmSuggest(context.Background(), llmTxn{TxnID: "t1", Name: "WOOLWORTHS 1234", Amount: 82.4}); err != nil {
		t.Fatal(err)
	}
	// The settings test question has no transaction and isn't kept.
	a.llmSuggest(context.Background(), llmTxn{Name: "WOOLWORTHS"})
	var n int
	a.db.QueryRow(`SELECT COUNT(*) FROM ai_suggestions`).Scan(&n)
	if n != 1 {
		t.Fatalf("want 1 kept suggestion, got %d", n)
	}

	if _, _, err := a.categorizeTxn("t1", "Groceries", false, "telegram"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.categorizeTxn("t2", "Dining Out", false, "web"); err != nil {
		t.Fatal(err)
	}
	// A change of mind: the first choice for t1 is superseded, and the app's original guess is kept.
	if _, _, err := a.categorizeTxn("t1", "Household", false, "web"); err != nil {
		t.Fatal(err)
	}

	resp := newClient(t, a).get("/api/ai-log")
	body, _ := io.ReadAll(resp.Body)
	var out struct {
		Rows []struct {
			Txn, Channel, PrevCat, PrevSrc, AICat, AIModel, AIReason, Chosen, Account string
			PrevConf, AIConf                                                          int
			Superseded                                                                bool
		} `json:"rows"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	if len(out.Rows) != 3 {
		t.Fatalf("want 3 rows, got %+v", out.Rows)
	}
	r1, r2, r3 := out.Rows[0], out.Rows[1], out.Rows[2]
	if r1.Txn != "t1" || r1.Channel != "telegram" || r1.AICat != "Groceries" || r1.AIConf != 85 || r1.Chosen != "Groceries" ||
		r1.PrevCat != "Shopping" || r1.PrevSrc != "fuzzy" || r1.PrevConf != 40 || r1.AIModel != llmAnthropicModel ||
		r1.AIReason != "Supermarket chain." || r1.Account != "Everyday" || !r1.Superseded {
		t.Errorf("first choice: %+v", r1)
	}
	if r2.Txn != "t2" || r2.AICat != "" || r2.Chosen != "Dining Out" || r2.Channel != "web" || r2.Superseded {
		t.Errorf("choice without AI: %+v", r2)
	}
	if r3.Txn != "t1" || r3.Chosen != "Household" || r3.AICat != "Groceries" || r3.PrevCat != "Shopping" || r3.Superseded {
		t.Errorf("change of mind: %+v", r3)
	}
}

func TestAIPageAndWebCategoryLogged(t *testing.T) {
	a := testApp(t)
	a.db.Exec(`INSERT INTO accounts(plaid_account_id,name) VALUES('acct','Everyday')`)
	addTxn(t, a, "t1", "2026-03-01", "COFFEE", 4.5, "Uncategorized", 0, false, "")
	c := newClient(t, a)
	c.post("/txn/category", url.Values{"id": {"t1"}, "category": {"Dining Out"}})
	var ch string
	a.db.QueryRow(`SELECT channel FROM cat_log WHERE txn_id='t1'`).Scan(&ch)
	if ch != "web" {
		t.Errorf("web choice should be logged, got %q", ch)
	}
	resp := c.get("/ai")
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || !strings.Contains(string(body), "AI accuracy") || !strings.Contains(string(body), "c-cal") {
		t.Errorf("AI page: %d", resp.StatusCode)
	}
}

func TestRemoveDemoForgetsItsLog(t *testing.T) {
	a := testApp(t)
	a.db.Exec(`INSERT INTO accounts(plaid_account_id,name) VALUES('acct','Everyday')`)
	addTxn(t, a, "t1", "2026-03-01", "COFFEE", 4.5, "Uncategorized", 0, false, "")
	a.db.Exec(`INSERT INTO accounts(plaid_account_id,name) VALUES(?, 'Demo')`, demoPrefix+"x")
	a.db.Exec(`INSERT INTO transactions(plaid_txn_id,account_id,date,name,amount) VALUES('d1',?,'2026-03-01','DEMO',1)`, demoPrefix+"x")
	a.categorizeTxn("t1", "Dining Out", false, "web")
	a.categorizeTxn("d1", "Dining Out", false, "web")
	if err := removeDemo(a.db); err != nil {
		t.Fatal(err)
	}
	var n int
	a.db.QueryRow(`SELECT COUNT(*) FROM cat_log`).Scan(&n)
	if n != 1 {
		t.Errorf("only the real transaction's log should remain, got %d", n)
	}
}
