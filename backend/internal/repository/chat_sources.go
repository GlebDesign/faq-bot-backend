package repository

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"faqbot/backend/internal/db"
	"faqbot/backend/internal/models"
)

var sourceDocumentID = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)

func verifiedChatSources(ctx context.Context, tx *sql.Tx, account, agent string, answer *models.GeneratedAnswer, cabinet bool) ([]models.CabinetSource, error) {
	if len(answer.Sources) > 5 || answer.KnowledgeRevision < 1 {
		return nil, nil
	}
	var showPublicSources bool
	err := tx.QueryRowContext(ctx, `SELECT public_sources_enabled FROM agents
 WHERE account_id=$1 AND id=$2 AND active_knowledge_revision=$3 AND status='published' AND deleted_at IS NULL
 FOR SHARE`, account, agent, answer.KnowledgeRevision).Scan(&showPublicSources)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, db.WrapError("lock active knowledge revision", err)
	}

	verified := make([]models.CabinetSource, 0, len(answer.Sources))
	for i, source := range answer.Sources {
		if !sourceDocumentID.MatchString(source.DocumentID) || source.DocumentVersion < 1 ||
			!validGeneratedText(source.Excerpt, 1000) || len(source.ChunkID) != 64 {
			return nil, nil
		}
		if _, err := hex.DecodeString(source.ChunkID); err != nil {
			return nil, nil
		}
		var number int
		var page int32
		var name, content, heading string
		err := tx.QueryRowContext(ctx, `SELECT d.name, c.chunk->>'content', c.chunk->>'heading',
 (c.chunk->>'number')::int, (c.chunk->>'page')::int
 FROM documents d JOIN document_versions v
 ON (v.account_id,v.agent_id,v.document_id)=(d.account_id,d.agent_id,d.id)
 JOIN jobs j ON j.id=v.current_job_id
 JOIN document_index_chunks idx ON idx.job_id=j.id
 CROSS JOIN LATERAL (SELECT idx.chunks->$5::text AS chunk) c
 WHERE d.account_id=$1 AND d.agent_id=$2 AND d.id=$3 AND d.tombstoned_at IS NULL
 AND v.version=$4 AND v.version<=d.current_version AND v.status='ready' AND v.knowledge_revision<=$6
 AND j.knowledge_revision<=$6 AND j.status='completed' AND j.event_type IN ('document.index','document.reindex')
 AND NOT EXISTS (
   SELECT 1 FROM document_versions newer
   WHERE (newer.account_id,newer.agent_id,newer.document_id)=(v.account_id,v.agent_id,v.document_id)
   AND newer.version>v.version AND newer.version<=d.current_version
   AND newer.status='ready' AND newer.knowledge_revision<=$6
 )
 AND c.chunk IS NOT NULL`, account, agent, source.DocumentID, source.DocumentVersion, source.ChunkID,
			answer.KnowledgeRevision).Scan(&name, &content, &heading, &number, &page)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, db.WrapError("verify chat source", err)
		}
		excerpt := strings.Join(strings.Fields(source.Excerpt), " ")
		if !strings.Contains(strings.Join(strings.Fields(content), " "), excerpt) {
			return nil, nil
		}
		if cabinet || showPublicSources {
			locator := strings.TrimSpace(heading)
			switch {
			case page > 0:
				locator = fmt.Sprintf("Страница %d", page)
			case locator == "":
				locator = fmt.Sprintf("Фрагмент %d", number+1)
			}
			verified = append(verified, models.CabinetSource{
				CitationID: fmt.Sprintf("cite_%d", i+1), DisplayName: name, Locator: locator,
				Excerpt: excerpt, DocumentID: source.DocumentID, DocumentVersion: source.DocumentVersion,
				KnowledgeRevision: answer.KnowledgeRevision,
			})
		}
	}
	return verified, nil
}
