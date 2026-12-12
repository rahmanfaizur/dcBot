package commands

import "testing"

func TestParseTriviaBatch(t *testing.T) {
	raw := "<think>planning {not json}</think>```json\n" + `{"questions":[
		{"question":"Which band released Abbey Road?","choices":["The Beatles","Queen","ABBA","Oasis"],"correct":0,"explain":"1969 album."},
		{"question":"Broken: only three choices","choices":["a","b","c"],"correct":0},
		{"question":"Broken: duplicate choices","choices":["x","x","y","z"],"correct":1},
		{"question":"Which band released Abbey Road?","choices":["1","2","3","4"],"correct":0},
		{"question":"Bad index","choices":["a","b","c","d"],"correct":7}
	]}` + "\n```"
	qs, err := parseTriviaBatch(raw)
	if err != nil {
		t.Fatalf("parseTriviaBatch: %v", err)
	}
	if len(qs) != 1 {
		t.Fatalf("got %d questions, want 1 valid (dupes/broken dropped)", len(qs))
	}
	if got := qs[0].Choices[qs[0].Correct]; got != "The Beatles" {
		t.Errorf("correct choice after shuffle = %q, want The Beatles", got)
	}
}

func TestParseTriviaBatchRejectsGarbage(t *testing.T) {
	if _, err := parseTriviaBatch("sorry, I can't"); err == nil {
		t.Error("expected error for non-JSON reply")
	}
}
