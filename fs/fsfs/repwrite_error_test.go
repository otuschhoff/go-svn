package fsfs

import (
	"errors"
	"os"
	"strings"
	"testing"
)

func TestAppendTextMissingProtorev(t *testing.T) {
	tx := &Transaction{filesystem: concurrentRepo(t), name: "missing"}
	err := tx.appendText(t.Context(), &txnNode{newNode: true}, strings.NewReader("text"))
	if !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "open protorev for append") {
		t.Fatalf("expected append context and missing file cause, got %v", err)
	}
}
