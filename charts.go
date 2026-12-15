package main

import (
	"bytes"
	"encoding/json"
	"net/http"
)

type apiAccount struct{ ID, Name string }
type apiCategory struct{ Name, Group string }

// apiTransactions returns every transaction in a compact form; the Charts page filters and
// aggregates in the browser so every control responds instantly.
func (a *app) apiTransactions(w http.ResponseWriter, r *http.Request) {
	rows, err := a.db.Query(`SELECT t.date, t.amount, t.category, t.account_id, t.name
		FROM transactions t WHERE t.ignored=0 ORDER BY t.date LIMIT 200000`)
	if err != nil {
		fail(w, err, 500)
		return
	}
	defer rows.Close()
	// Encode each row straight into one byte buffer instead of first holding every transaction as
	// a slice of boxed values (several times the size of the JSON itself). The buffer is complete
	// before anything is sent, so the database connection is never held while a slow client reads.
	var buf bytes.Buffer
	buf.WriteString(`{"txns":[`)
	enc := json.NewEncoder(&buf)
	for first := true; rows.Next(); first = false {
		var d, c, acct, n string
		var amt float64
		if err := rows.Scan(&d, &amt, &c, &acct, &n); err != nil {
			fail(w, err, 500)
			return
		}
		if !first {
			buf.WriteByte(',')
		}
		enc.Encode([5]any{d, amt, c, acct, n}) // same [date, amount, category, account, name] rows as before
	}
	buf.WriteString(`]`)
	rows.Close() // free the (single) connection for the queries below
	var accts []apiAccount
	ar, err := a.db.Query(`SELECT plaid_account_id, name || CASE WHEN mask<>'' THEN ' ••'||mask ELSE '' END FROM accounts ORDER BY name`)
	if err == nil {
		for ar.Next() {
			var x apiAccount
			ar.Scan(&x.ID, &x.Name)
			accts = append(accts, x)
		}
		ar.Close()
	}
	cats := make([]apiCategory, 0, len(taxonomy))
	for _, c := range taxonomy {
		cats = append(cats, apiCategory{c.Name, c.Group})
	}
	rest, _ := json.Marshal(map[string]any{
		"accounts": accts, "categories": cats,
		"groups": []string{gIncome, gEss, gDisc, gDebt, gRisk, gNeut},
	})
	buf.WriteByte(',')
	buf.Write(rest[1:]) // the rest of the object: "accounts", "categories", "groups"
	w.Header().Set("Content-Type", "application/json")
	w.Write(buf.Bytes())
}

func (a *app) chartsPage(w http.ResponseWriter, r *http.Request) {
	a.tpl.ExecuteTemplate(w, "charts.html", nil)
}
