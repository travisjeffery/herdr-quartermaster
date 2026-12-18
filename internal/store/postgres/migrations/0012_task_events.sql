-- Task changes in the sequenced event log (qm_core.events), written by
-- deferred triggers in the transaction that makes the change.
--
-- Executed under SET LOCAL ROLE qm_owner so every object is owned by
-- qm_owner. The functions are SECURITY DEFINER: qm_worker writes tasks but
-- has no access to qm_core.events or qm_core.event_log_meta, and neither
-- operational role may append an operator event directly.
--
-- Because they run as qm_owner for whichever role writes a task, nothing in
-- them may resolve to an object the caller controls. The operational roles
-- have TEMP on the database, and a temporary schema that is not named in
-- search_path is searched first for tables and types. So every function
-- names pg_temp last in its search_path and schema-qualifies every type,
-- function and table it uses.
--
-- An event is a hint that something changed, never the record: a failure to
-- write one is downgraded to a WARNING and the task write commits. Each
-- trigger function wraps its whole body, the append included, in one
-- exception block; the append functions below it raise.

-- The event log's NOTIFY trigger function (migration 0003) is not SECURITY
-- DEFINER, but from here on it also fires for rows the functions below
-- insert, and then it runs as qm_owner too. It is redefined with the same
-- care; what it does is unchanged.
CREATE OR REPLACE FUNCTION qm_core.notify_event_insert() RETURNS TRIGGER
LANGUAGE plpgsql
SET search_path = pg_catalog, pg_temp AS $$
BEGIN
    PERFORM pg_catalog.pg_notify(
        'qm_events'::pg_catalog.text,
        pg_catalog.concat(
            NEW.seq::pg_catalog.text, ':',
            pg_catalog.left(NEW.kind, 64), ':',
            pg_catalog.left(COALESCE(NEW.task_id, ''::pg_catalog.text), 128))
    );
    RETURN NEW;
END;
$$;

-- Free text (a label, an actor) reaches an event only as a bounded
-- identifier with control characters removed.
CREATE OR REPLACE FUNCTION qm_core.event_ident(p_value pg_catalog.text) RETURNS pg_catalog.text
LANGUAGE sql
IMMUTABLE
SET search_path = pg_catalog, pg_temp AS $$
    SELECT pg_catalog.left(pg_catalog.regexp_replace(COALESCE(p_value, ''::pg_catalog.text), '[[:cntrl:]]'::pg_catalog.text, ''::pg_catalog.text, 'g'::pg_catalog.text), 128);
$$;

-- qm_core.append_operator_event appends one qmp/1 event for the operator
-- audience. It takes the event_log_meta row lock EventStore.Append takes, so
-- appenders serialize and seq order stays commit order; called from a
-- deferred trigger, the lock is held only while the transaction commits. It
-- raises on failure: the trigger function that calls it holds the guard.
CREATE OR REPLACE FUNCTION qm_core.append_operator_event(
    p_kind pg_catalog.text, p_task pg_catalog.text, p_subject pg_catalog.jsonb, p_data pg_catalog.jsonb)
RETURNS pg_catalog.void
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp AS $$
DECLARE
    v_lineage pg_catalog.text;
    v_epoch   pg_catalog.text;
    v_mint    pg_catalog.text;
    v_id      pg_catalog.text;
    v_at      pg_catalog.timestamptz;
BEGIN
    IF p_kind IS NULL OR p_kind !~ '^[a-z][a-z0-9_]*\.[a-z][a-z0-9_]*$'::pg_catalog.text THEN
        RAISE EXCEPTION 'invalid event kind %', COALESCE(p_kind, '<null>'::pg_catalog.text);
    END IF;
    IF p_subject IS NULL OR pg_catalog.jsonb_typeof(p_subject) IS DISTINCT FROM 'object'::pg_catalog.text THEN
        RAISE EXCEPTION 'event subject must be a JSON object';
    END IF;

    -- lin-<16 hex> and ep-<16 hex>, as the Go appender mints them. The
    -- version and variant digits of a UUID are not random; its first and
    -- last eight hex digits are.
    v_mint := pg_catalog.replace(pg_catalog.gen_random_uuid()::pg_catalog.text, '-'::pg_catalog.text, ''::pg_catalog.text);
    v_lineage := pg_catalog.concat('lin-', pg_catalog.left(v_mint, 8), pg_catalog.right(v_mint, 8));
    v_mint := pg_catalog.replace(pg_catalog.gen_random_uuid()::pg_catalog.text, '-'::pg_catalog.text, ''::pg_catalog.text);
    v_epoch := pg_catalog.concat('ep-', pg_catalog.left(v_mint, 8), pg_catalog.right(v_mint, 8));
    INSERT INTO qm_core.event_log_meta (id, lineage, epoch)
    VALUES (1, v_lineage, v_epoch)
    ON CONFLICT (id) DO NOTHING;

    SELECT CASE WHEN m.lineage = ''::pg_catalog.text THEN v_lineage ELSE m.lineage END,
           CASE WHEN m.epoch = ''::pg_catalog.text THEN v_epoch ELSE m.epoch END
      INTO v_lineage, v_epoch
      FROM qm_core.event_log_meta m
     WHERE m.id = 1
       FOR UPDATE;
    UPDATE qm_core.event_log_meta m
       SET lineage = v_lineage, epoch = v_epoch, updated_at = pg_catalog.now()
     WHERE m.id = 1 AND (m.lineage = ''::pg_catalog.text OR m.epoch = ''::pg_catalog.text);

    v_id := pg_catalog.concat('evt-', pg_catalog.right(pg_catalog.replace(pg_catalog.gen_random_uuid()::pg_catalog.text, '-'::pg_catalog.text, ''::pg_catalog.text), 12));
    v_at := pg_catalog.clock_timestamp();
    INSERT INTO qm_core.events
        (event_id, lineage, epoch, kind, audience, audiences, task_id, payload, created_at)
    VALUES (
        v_id, v_lineage, v_epoch, p_kind, 'operator'::pg_catalog.text, ARRAY['operator'::pg_catalog.text],
        (SELECT t.id FROM qm_core.tasks t WHERE t.id = NULLIF(p_task, ''::pg_catalog.text)),
        pg_catalog.jsonb_build_object(
            'v', 1,
            'id', v_id,
            'kind', p_kind,
            'at', pg_catalog.to_char(pg_catalog.timezone('UTC'::pg_catalog.text, v_at), 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'::pg_catalog.text),
            'audience', pg_catalog.jsonb_build_array('operator'::pg_catalog.text),
            'subject', p_subject,
            'data', COALESCE(p_data, pg_catalog.jsonb_build_object())
        ),
        v_at
    );
END;
$$;

-- qm_core.append_task_event appends a task.* event about p_task, unless the
-- task no longer exists. Like append_operator_event it raises on failure.
CREATE OR REPLACE FUNCTION qm_core.append_task_event(p_kind pg_catalog.text, p_task pg_catalog.text, p_data pg_catalog.jsonb)
RETURNS pg_catalog.void
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp AS $$
BEGIN
    IF p_task IS NULL OR p_task = ''::pg_catalog.text
       OR NOT EXISTS (SELECT 1 FROM qm_core.tasks t WHERE t.id = p_task) THEN
        RETURN;
    END IF;
    PERFORM qm_core.append_operator_event(p_kind, p_task, pg_catalog.jsonb_build_object('bead', p_task), p_data);
END;
$$;

-- Trigger functions. Payloads carry identifiers and field names only: never
-- a title, a description or a note body.
CREATE OR REPLACE FUNCTION qm_core.task_event_on_task() RETURNS TRIGGER
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp AS $$
DECLARE
    v_fields pg_catalog.text[] := ARRAY[]::pg_catalog.text[];
BEGIN
    IF TG_OP = 'INSERT' THEN
        PERFORM qm_core.append_task_event('task.created', NEW.id,
            pg_catalog.jsonb_strip_nulls(pg_catalog.jsonb_build_object('status', NEW.status, 'parent', NEW.parent_id)));
        RETURN NULL;
    END IF;
    IF OLD.title IS DISTINCT FROM NEW.title THEN v_fields := pg_catalog.array_append(v_fields, 'title'::pg_catalog.text); END IF;
    IF OLD.priority IS DISTINCT FROM NEW.priority THEN v_fields := pg_catalog.array_append(v_fields, 'priority'::pg_catalog.text); END IF;
    IF OLD.issue_type IS DISTINCT FROM NEW.issue_type THEN v_fields := pg_catalog.array_append(v_fields, 'issue_type'::pg_catalog.text); END IF;
    IF OLD.assignee IS DISTINCT FROM NEW.assignee THEN v_fields := pg_catalog.array_append(v_fields, 'assignee'::pg_catalog.text); END IF;
    IF OLD.parent_id IS DISTINCT FROM NEW.parent_id THEN v_fields := pg_catalog.array_append(v_fields, 'parent_id'::pg_catalog.text); END IF;
    IF OLD.description IS DISTINCT FROM NEW.description THEN v_fields := pg_catalog.array_append(v_fields, 'description'::pg_catalog.text); END IF;
    IF OLD.design IS DISTINCT FROM NEW.design THEN v_fields := pg_catalog.array_append(v_fields, 'design'::pg_catalog.text); END IF;
    IF OLD.acceptance_criteria IS DISTINCT FROM NEW.acceptance_criteria THEN v_fields := pg_catalog.array_append(v_fields, 'acceptance_criteria'::pg_catalog.text); END IF;
    IF OLD.close_reason IS DISTINCT FROM NEW.close_reason THEN v_fields := pg_catalog.array_append(v_fields, 'close_reason'::pg_catalog.text); END IF;
    IF OLD.defer_until IS DISTINCT FROM NEW.defer_until THEN v_fields := pg_catalog.array_append(v_fields, 'defer_until'::pg_catalog.text); END IF;
    IF OLD.pinned IS DISTINCT FROM NEW.pinned THEN v_fields := pg_catalog.array_append(v_fields, 'pinned'::pg_catalog.text); END IF;
    IF OLD.status IS DISTINCT FROM NEW.status THEN
        PERFORM qm_core.append_task_event('task.status_changed', NEW.id,
            pg_catalog.jsonb_build_object('from', OLD.status, 'to', NEW.status, 'fields', pg_catalog.to_jsonb(v_fields)));
    ELSIF pg_catalog.cardinality(v_fields) > 0 THEN
        PERFORM qm_core.append_task_event('task.updated', NEW.id,
            pg_catalog.jsonb_build_object('fields', pg_catalog.to_jsonb(v_fields)));
    END IF;
    RETURN NULL;
EXCEPTION WHEN OTHERS THEN
    RAISE WARNING 'qm_core.task_event_on_task dropped: % (SQLSTATE %)', SQLERRM, SQLSTATE;
    RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION qm_core.task_event_on_note() RETURNS TRIGGER
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp AS $$
BEGIN
    PERFORM qm_core.append_task_event('task.note_added', NEW.task_id,
        pg_catalog.jsonb_build_object('seq', NEW.seq, 'actor', qm_core.event_ident(NEW.actor)));
    RETURN NULL;
EXCEPTION WHEN OTHERS THEN
    RAISE WARNING 'qm_core.task_event_on_note dropped: % (SQLSTATE %)', SQLERRM, SQLSTATE;
    RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION qm_core.task_event_on_label() RETURNS TRIGGER
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        PERFORM qm_core.append_task_event('task.label_removed', OLD.task_id,
            pg_catalog.jsonb_build_object('label', qm_core.event_ident(OLD.label)));
    ELSE
        PERFORM qm_core.append_task_event('task.label_added', NEW.task_id,
            pg_catalog.jsonb_build_object('label', qm_core.event_ident(NEW.label)));
    END IF;
    RETURN NULL;
EXCEPTION WHEN OTHERS THEN
    RAISE WARNING 'qm_core.task_event_on_label dropped: % (SQLSTATE %)', SQLERRM, SQLSTATE;
    RETURN NULL;
END;
$$;

-- An external dependency target is free text, so only the fact that it is
-- external is carried.
CREATE OR REPLACE FUNCTION qm_core.task_event_on_dependency() RETURNS TRIGGER
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp AS $$
DECLARE
    v_row  qm_core.task_dependencies%ROWTYPE;
    v_kind pg_catalog.text;
BEGIN
    IF TG_OP = 'DELETE' THEN
        v_row := OLD;
        v_kind := 'task.dep_removed';
    ELSE
        v_row := NEW;
        v_kind := 'task.dep_added';
    END IF;
    PERFORM qm_core.append_task_event(v_kind, v_row.task_id,
        pg_catalog.jsonb_strip_nulls(pg_catalog.jsonb_build_object(
            'depends_on', v_row.depends_on_task_id,
            'external', CASE WHEN v_row.depends_on_external IS NOT NULL THEN true END,
            'type', v_row.dep_type)));
    RETURN NULL;
EXCEPTION WHEN OTHERS THEN
    RAISE WARNING 'qm_core.task_event_on_dependency dropped: % (SQLSTATE %)', SQLERRM, SQLSTATE;
    RETURN NULL;
END;
$$;

-- Deferred constraint triggers: they run when the writing transaction
-- commits, so the append lock is never held across a writer's own work, and
-- a row a savepoint rolled back raises nothing.
DROP TRIGGER IF EXISTS trg_tasks_event_insert ON qm_core.tasks;
CREATE CONSTRAINT TRIGGER trg_tasks_event_insert
    AFTER INSERT ON qm_core.tasks
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION qm_core.task_event_on_task();

-- The WHEN condition is evaluated at the update, not at commit: an
-- updated_at-only touch (every note bumps it) queues nothing.
DROP TRIGGER IF EXISTS trg_tasks_event_update ON qm_core.tasks;
CREATE CONSTRAINT TRIGGER trg_tasks_event_update
    AFTER UPDATE ON qm_core.tasks
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW
    WHEN (OLD.status IS DISTINCT FROM NEW.status
       OR OLD.title IS DISTINCT FROM NEW.title
       OR OLD.priority IS DISTINCT FROM NEW.priority
       OR OLD.issue_type IS DISTINCT FROM NEW.issue_type
       OR OLD.assignee IS DISTINCT FROM NEW.assignee
       OR OLD.parent_id IS DISTINCT FROM NEW.parent_id
       OR OLD.description IS DISTINCT FROM NEW.description
       OR OLD.design IS DISTINCT FROM NEW.design
       OR OLD.acceptance_criteria IS DISTINCT FROM NEW.acceptance_criteria
       OR OLD.close_reason IS DISTINCT FROM NEW.close_reason
       OR OLD.defer_until IS DISTINCT FROM NEW.defer_until
       OR OLD.pinned IS DISTINCT FROM NEW.pinned)
    EXECUTE FUNCTION qm_core.task_event_on_task();

DROP TRIGGER IF EXISTS trg_task_notes_event ON qm_core.task_notes;
CREATE CONSTRAINT TRIGGER trg_task_notes_event
    AFTER INSERT ON qm_core.task_notes
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION qm_core.task_event_on_note();

DROP TRIGGER IF EXISTS trg_task_labels_event ON qm_core.task_labels;
CREATE CONSTRAINT TRIGGER trg_task_labels_event
    AFTER INSERT OR DELETE ON qm_core.task_labels
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION qm_core.task_event_on_label();

DROP TRIGGER IF EXISTS trg_task_dependencies_event ON qm_core.task_dependencies;
CREATE CONSTRAINT TRIGGER trg_task_dependencies_event
    AFTER INSERT OR DELETE ON qm_core.task_dependencies
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION qm_core.task_event_on_dependency();

-- Retention. task.* events are a window onto recent change and the task
-- tables remain the record, so the ticker drops old ones. The rest of the
-- log stays append-only for qm_app: this deletes task.* rows only, and never
-- ones younger than a day. floor_seq does not move, so no cursor expires; a
-- reader simply finds fewer task.* events behind it. The newest row of the
-- log is never deleted either, whatever its age: readers take the log's
-- position from max(seq), and it must not move backwards.
CREATE OR REPLACE FUNCTION qm_core.prune_task_events(p_before pg_catalog.timestamptz) RETURNS pg_catalog.int8
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp AS $$
DECLARE
    v_count pg_catalog.int8;
BEGIN
    IF p_before IS NULL OR p_before > pg_catalog.now() - '1 day'::pg_catalog.interval THEN
        RAISE EXCEPTION 'prune_task_events: cutoff must be at least a day old'
            USING ERRCODE = '22023';
    END IF;
    DELETE FROM qm_core.events e
     WHERE pg_catalog.starts_with(e.kind, 'task.'::pg_catalog.text)
       AND e.created_at < p_before
       AND e.seq < (SELECT pg_catalog.max(n.seq) FROM qm_core.events n);
    GET DIAGNOSTICS v_count = ROW_COUNT;
    RETURN v_count;
END;
$$;

REVOKE ALL ON FUNCTION qm_core.event_ident(pg_catalog.text) FROM PUBLIC;
REVOKE ALL ON FUNCTION qm_core.append_operator_event(pg_catalog.text, pg_catalog.text, pg_catalog.jsonb, pg_catalog.jsonb) FROM PUBLIC;
REVOKE ALL ON FUNCTION qm_core.append_task_event(pg_catalog.text, pg_catalog.text, pg_catalog.jsonb) FROM PUBLIC;
REVOKE ALL ON FUNCTION qm_core.task_event_on_task() FROM PUBLIC;
REVOKE ALL ON FUNCTION qm_core.task_event_on_note() FROM PUBLIC;
REVOKE ALL ON FUNCTION qm_core.task_event_on_label() FROM PUBLIC;
REVOKE ALL ON FUNCTION qm_core.task_event_on_dependency() FROM PUBLIC;
REVOKE ALL ON FUNCTION qm_core.prune_task_events(pg_catalog.timestamptz) FROM PUBLIC;

-- The trigger functions run as qm_owner for whichever role writes the task;
-- the append functions are theirs alone to call. Only qm_app (the ticker)
-- prunes.
GRANT EXECUTE ON FUNCTION qm_core.prune_task_events(pg_catalog.timestamptz) TO qm_app;
