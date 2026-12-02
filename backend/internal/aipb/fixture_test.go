package aipb

import (
	"encoding/json"
	"os"
	"testing"

	"google.golang.org/protobuf/proto"
)

func TestWireFixture(t *testing.T) {
	data, err := os.ReadFile("../../../contracts/ai/fixtures.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Question string `json:"question"`
		Request  []byte `json:"request_base64"`
	}
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	var req GenerateAnswerRequest
	if err := proto.Unmarshal(f.Request, &req); err != nil {
		t.Fatal(err)
	}
	if req.GetQuestion() != f.Question || req.GetKnowledgeRevision() != 7 || req.GetRequestId() != "wire-request-1" {
		t.Fatal("wire fixture fields differ")
	}
}
