package messaging

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v5"
)

func TestAMQPFixtures(t *testing.T) {
	const dir = "../../../contracts/amqp/"
	schema, err := jsonschema.Compile(dir + "schema-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(dir + "fixtures-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixtures []struct {
		Name    string
		Valid   bool
		Message json.RawMessage
	}
	if err := json.Unmarshal(data, &fixtures); err != nil {
		t.Fatal(err)
	}
	for _, f := range fixtures {
		t.Run(f.Name, func(t *testing.T) {
			var value any
			d := json.NewDecoder(bytes.NewReader(f.Message))
			d.UseNumber()
			if err := d.Decode(&value); err != nil {
				t.Fatal(err)
			}
			if err := schema.Validate(value); (err == nil) != f.Valid {
				t.Fatalf("unexpected validation result: %v", err)
			}
			if !f.Valid {
				return
			}
			var message Message
			if err := json.Unmarshal(f.Message, &message); err != nil {
				t.Fatal(err)
			}
			out, err := json.Marshal(message)
			if err != nil {
				t.Fatal(err)
			}
			var roundtrip any
			d = json.NewDecoder(bytes.NewReader(out))
			d.UseNumber()
			if err := d.Decode(&roundtrip); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(value, roundtrip) {
				t.Fatal("Go changed fixture payload")
			}
			if err := schema.Validate(roundtrip); err != nil {
				t.Fatal(err)
			}
			exchange, key := Route(message.EventType)
			if message.Status == "" && (exchange != "faq.jobs" || key != message.EventType) ||
				message.Status != "" && (exchange != "faq.job-results" || key != "jobs."+message.Status) {
				t.Fatal("unexpected message route")
			}
		})
	}
}

func TestDecodeResultFixtures(t *testing.T) {
	data, err := os.ReadFile("../../../contracts/amqp/fixtures-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixtures []struct {
		Name    string
		Valid   bool
		Message json.RawMessage
	}
	if err := json.Unmarshal(data, &fixtures); err != nil {
		t.Fatal(err)
	}
	for _, f := range fixtures {
		var msg Message
		if err := json.Unmarshal(f.Message, &msg); err != nil {
			t.Fatal(err)
		}
		if msg.Status == "" {
			continue
		}
		t.Run(f.Name, func(t *testing.T) {
			_, key := Route(msg.EventType)
			_, err := DecodeResult(f.Message, msg.EventType, key)
			if (err == nil) != f.Valid {
				t.Fatalf("valid=%v error=%v", f.Valid, err)
			}
			if _, err := DecodeResult(f.Message, msg.EventType, "wrong"); err == nil {
				t.Fatal("wrong routing accepted")
			}
			if _, err := DecodeResult(f.Message, "wrong", key); err == nil {
				t.Fatal("wrong type accepted")
			}
		})
	}
}

func TestDecodeResultRejectsMalformed(t *testing.T) {
	for _, body := range [][]byte{nil, []byte("{}"), []byte("null"), []byte("{}{}"), bytes.Repeat([]byte("x"), (2<<20)+1)} {
		if _, err := DecodeResult(body, "", "jobs.completed"); err == nil {
			t.Fatal("invalid body accepted")
		}
	}
}
