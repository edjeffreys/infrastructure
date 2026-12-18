package main

import (
	"context"
	"slices"
	"testing"
)

func chatReply(content string) []byte {
	return []byte(`{"choices":[{"message":{"content":` + jsonString(content) + `}}],"usage":{"cost":0.004}}`)
}

func jsonString(s string) string {
	b := []byte{'"'}
	for _, r := range s {
		switch r {
		case '"', '\\':
			b = append(b, '\\', byte(r))
		default:
			b = append(b, string(r)...)
		}
	}
	return string(append(b, '"'))
}

func TestParseReview(t *testing.T) {
	r := mustRules(t, testRules)
	for _, c := range []struct {
		name, content, label, trip string
		fails                      bool
	}{
		{"new trip", `{"label":"Holidays","trip":"Holidays/2027-03 Lisbon","reason":"flight"}`, "Holidays", "Holidays/2027-03 Lisbon", false},
		{"accented place", `{"label":"Holidays","trip":"Holidays/2027-07 Málaga","reason":"hotel"}`, "Holidays", "Holidays/2027-07 Málaga", false},
		{"malformed trip dropped", `{"label":"Holidays","trip":"Holidays/March Lisbon","reason":"x"}`, "Holidays", "", false},
		{"trip outside Holidays dropped", `{"label":"Holidays","trip":"Holidays/2027-03 ../Clutter","reason":"x"}`, "Holidays", "", false},
		{"trip on another label dropped", `{"label":"Orders","trip":"Holidays/2027-03 Lisbon","reason":"x"}`, "Orders", "", false},
		{"person", `{"label":"none","trip":"","reason":"a friend"}`, noLabel, "", false},
		{"unknown label", `{"label":"Spam","trip":"","reason":"x"}`, "", "", true},
		{"not json", `Sure! Here is the label: Holidays`, "", "", true},
	} {
		rv, cost, err := parseReview(r, chatReply(c.content))
		if (err != nil) != c.fails {
			t.Errorf("%s: err %v", c.name, err)
			continue
		}
		if !c.fails && (rv.Label != c.label || rv.Trip != c.trip || cost != 0.004) {
			t.Errorf("%s: got %+v cost %v", c.name, rv, cost)
		}
	}
}

func reviewTriager(t *testing.T) *triager {
	tr := &triager{rules: mustRules(t, testRules), cfg: config{dryRun: true}, ids: map[string]string{
		"Holidays": "L_h", "Holidays/2027-03 Lisbon": "L_lis", "Orders": "L_o", "Clutter": "L_c", "Dev": "L_d", "Solent": "L_s",
	}}
	tr.names = map[string]string{}
	for n, id := range tr.ids {
		tr.names[id] = n
	}
	return tr
}

func TestFiledAs(t *testing.T) {
	tr := reviewTriager(t)
	for _, c := range []struct {
		name   string
		labels []string
		want   string
		ok     bool
	}{
		{"unlabelled", []string{"INBOX", "L_s"}, noLabel, true},
		{"holidays", []string{"INBOX", "L_h"}, "Holidays", true},
		{"already on a trip", []string{"INBOX", "L_h", "L_lis"}, "", false},
		{"two main labels", []string{"INBOX", "L_h", "L_o"}, "", false},
		{"archived", []string{"L_h"}, "", false},
	} {
		got, ok := tr.filedAs(email{Labels: c.labels})
		if got != c.want || ok != c.ok {
			t.Errorf("%s: got %q %v", c.name, got, ok)
		}
	}
}

func TestReviewChanges(t *testing.T) {
	tr := reviewTriager(t)
	ctx := context.Background()
	unread := email{Labels: []string{"INBOX", "UNREAD", "CATEGORY_UPDATES"}}

	add, remove, err := tr.reviewChanges(ctx, email{Labels: []string{"INBOX", "L_h"}}, "Holidays", review{Label: "Holidays", Trip: "holidays/2027-03 lisbon"})
	if err != nil || !slices.Equal(add, []string{"L_lis"}) || remove != nil {
		t.Errorf("existing trip, case-insensitive: add %v remove %v err %v", add, remove, err)
	}
	add, remove, err = tr.reviewChanges(ctx, email{Labels: []string{"INBOX", "L_h"}}, "Holidays", review{Label: "Holidays", Trip: "Holidays/2027-08 Oslo"})
	if err != nil || add != nil || remove != nil {
		t.Errorf("new trip in dry run creates nothing: add %v remove %v err %v", add, remove, err)
	}
	add, remove, _ = tr.reviewChanges(ctx, email{Labels: []string{"INBOX", "L_h"}}, "Holidays", review{Label: "Clutter"})
	if add != nil || remove != nil {
		t.Errorf("disagreeing with Jev's Holidays changes nothing: add %v remove %v", add, remove)
	}
	add, remove, _ = tr.reviewChanges(ctx, unread, noLabel, review{Label: "Clutter"})
	if !slices.Equal(add, []string{"L_c", "CATEGORY_PROMOTIONS"}) || !slices.Equal(remove, []string{"CATEGORY_UPDATES", "UNREAD"}) {
		t.Errorf("unsure resolved to Clutter: add %v remove %v", add, remove)
	}
	_, remove, _ = tr.reviewChanges(ctx, unread, noLabel, review{Label: "Dev"})
	if slices.Contains(remove, "UNREAD") {
		t.Errorf("Dev via Claude must stay unread, since its security question was never asked: remove %v", remove)
	}
	if add, remove, _ := tr.reviewChanges(ctx, unread, noLabel, review{Label: noLabel}); add != nil || remove != nil {
		t.Errorf("person stays untouched: add %v remove %v", add, remove)
	}
}
