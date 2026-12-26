-- +goose Up
-- NOTE: Rewriting preferences must not reorder sessions on upgrade.
DROP TRIGGER IF EXISTS update_sessions_updated_at;

UPDATE sessions
SET active_agent = (
    WITH picks(agent_id, pick) AS (
        -- NOTE: NULL denotes the local layer; no agent ID is reserved.
        SELECT NULL, json_extract(active_agent, '$.session_model')
        WHERE json_type(active_agent, '$.session_model') = 'object'
          AND json_type(active_agent, '$.session_selection') IS NULL
        UNION ALL
        SELECT key, CASE WHEN type = 'object' THEN value END
        FROM json_each(active_agent, '$.agent_picks')
        WHERE json_type(active_agent, '$.agent_picks') = 'object'
          AND json_type(active_agent, '$.agent_selections') IS NULL
    ), selections AS (
        SELECT agent_id, CASE
            WHEN agent_id = ''
              OR coalesce(json_type(pick, '$.inherited'), 'false') NOT IN ('true', 'false')
              OR coalesce(json_type(pick, '$.variant'), 'text') NOT IN ('text', 'array')
              OR coalesce(json_type(pick, '$.model.variant'), 'text') NOT IN ('text', 'array')
              OR EXISTS (SELECT 1 FROM json_each(pick, '$.variant') WHERE type <> 'text')
              OR EXISTS (SELECT 1 FROM json_each(pick, '$.model.variant') WHERE type <> 'text')
              OR EXISTS (SELECT 1 FROM json_each(pick)
                         WHERE key NOT IN ('model', 'inherited', 'variant'))
              OR EXISTS (SELECT 1 FROM json_each(pick, '$.model')
                         WHERE key NOT IN ('provider', 'model', 'variant'))
            THEN NULL
            WHEN json_type(pick, '$.model') IS NULL
              AND (json_type(pick, '$.inherited') = 'true' OR json_type(pick, '$.variant') IS NOT NULL)
            THEN pick
            -- NOTE: An outer variant overrides even with an empty stack.
            WHEN json_type(pick, '$.model.provider') = 'text'
              AND json_extract(pick, '$.model.provider') <> ''
              AND json_type(pick, '$.model.model') = 'text'
              AND json_extract(pick, '$.model.model') <> ''
              AND json_type(pick, '$.inherited') IS NOT 'true'
            THEN json_patch(json_extract(pick, '$.model'), json_remove(pick, '$.model'))
        END AS selection
        FROM picks
    ), converted AS (
        SELECT count(selection) = count(*) AND count(*) > 0 AS valid,
               max(selection) FILTER (WHERE agent_id IS NULL) AS local_pick,
               json_group_object(agent_id, json(selection))
                   FILTER (WHERE agent_id IS NOT NULL) AS tree_picks
        FROM selections
    )
    -- NOTE: Never discard an unreadable pick while replacing the old keys.
    SELECT CASE WHEN valid THEN json_patch(
        json_patch(active_agent, CASE WHEN local_pick IS NULL THEN '{}' ELSE
            json_object('session_model', NULL, 'session_selection', json(local_pick)) END),
        CASE WHEN tree_picks = '{}' THEN '{}' ELSE
            json_object('agent_picks', NULL, 'agent_selections', json(tree_picks)) END)
        ELSE active_agent END
    FROM converted
)
WHERE CASE WHEN json_valid(active_agent) THEN
    json_type(active_agent, '$.agent') = 'text'
    AND json_extract(active_agent, '$.agent') <> ''
    AND coalesce(json_type(active_agent, '$.think'), 'false') IN ('true', 'false')
    AND (json_type(active_agent, '$.session_model') = 'object'
         OR json_type(active_agent, '$.agent_picks') = 'object')
END;

-- +goose StatementBegin
CREATE TRIGGER update_sessions_updated_at
AFTER UPDATE ON sessions
BEGIN
    UPDATE sessions SET updated_at = strftime('%s', 'now') WHERE id = new.id;
END;
-- +goose StatementEnd

-- +goose Down
-- NOTE: New selections cannot reliably be distinguished from migrated ones.
SELECT 1;
