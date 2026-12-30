-- Coordination channels (DESIGN.md §11.7).
--
-- Conductor used to answer an overlap by refusing the second effort. That never stopped the
-- second effort; it only sent it somewhere Conductor could not see, and it threw away the
-- one moment at which both sides were identified, reachable, and still cheap to merge. A
-- channel keeps that moment: both tasks proceed, and they get a place to say what they have
-- already tried, what it showed, and where they are heading next.
--
-- What is deliberately NOT stored here, and why:
--
--   * No prompts, no transcripts, no model output. The product's standing promise (§12) is
--     that Conductor shares intent and territory, never the conversation. A message is
--     something a person or an agent chose to write and send, exactly like a task summary,
--     and the API clamps it to a summary's length before it arrives.
--   * No copy of a member task's title. It is read through the tasks table at query time so
--     that a private task's title stays redacted for non-owners, and does not leak by
--     having been snapshotted here when the channel opened.
--
-- The overlap key is what makes opening a channel idempotent: the same two tasks meeting
-- over the same territory resolve to the same row, so an agent polling `conductor check`
-- does not open a channel per poll, and a third task arriving at the same territory joins
-- the channel that is already there instead of starting a parallel one.

ALTER TABLE projects ADD COLUMN channel_seq bigint NOT NULL DEFAULT 0;

CREATE TABLE coordination_channels (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    project_id      uuid NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    ref             text NOT NULL,                 -- human-facing, e.g. CH-7
    overlap_key     text NOT NULL,                 -- deterministic identity of the overlap
    topic           text NOT NULL DEFAULT '',      -- a resource key, or 'similar intent'
    reason          text NOT NULL DEFAULT 'coordinate' CHECK (reason IN (
                        'coordinate','block_conflict','block_duplicate','suggest_join',
                        'suggest_split','suggest_wait','suggest_supersede',
                        'allow_with_warning','manual')),
    resources       jsonb NOT NULL DEFAULT '[]'::jsonb,
    visibility      text NOT NULL DEFAULT 'team_summary' CHECK (visibility IN (
                        'private','team_summary','team_artifacts','shared_debug')),
    state           text NOT NULL DEFAULT 'open' CHECK (state IN ('open','settled','closed')),
    opened_by       uuid REFERENCES principals(id) ON DELETE SET NULL,
    close_note      text NOT NULL DEFAULT '',
    opened_at       timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),
    closed_at       timestamptz,
    UNIQUE (project_id, ref),
    UNIQUE (project_id, overlap_key)
);

CREATE INDEX coordination_channels_open
    ON coordination_channels (project_id, updated_at DESC)
    WHERE state <> 'closed';

CREATE TABLE coordination_members (
    channel_id   uuid NOT NULL REFERENCES coordination_channels(id) ON DELETE CASCADE,
    task_id      uuid NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    principal_id uuid NOT NULL REFERENCES principals(id) ON DELETE CASCADE,
    role         text NOT NULL DEFAULT 'arriving' CHECK (role IN ('holder','arriving')),
    joined_at    timestamptz NOT NULL DEFAULT now(),
    left_at      timestamptz,
    PRIMARY KEY (channel_id, task_id)
);

CREATE INDEX coordination_members_by_task ON coordination_members (task_id);

CREATE TABLE coordination_messages (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    channel_id   uuid NOT NULL REFERENCES coordination_channels(id) ON DELETE CASCADE,
    project_id   uuid NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    principal_id uuid REFERENCES principals(id) ON DELETE SET NULL,
    task_id      uuid REFERENCES tasks(id) ON DELETE SET NULL,
    kind         text NOT NULL DEFAULT 'note' CHECK (kind IN (
                     'note','finding','direction','division','handoff')),
    body         text NOT NULL,
    system       boolean NOT NULL DEFAULT false,
    created_at   timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX coordination_messages_by_channel
    ON coordination_messages (channel_id, created_at);

-- conflict_edges.suggestion predates the coordinate outcome and pins the vocabulary with a
-- CHECK, so an edge carrying the new default would be rejected at write time.
ALTER TABLE conflict_edges DROP CONSTRAINT IF EXISTS conflict_edges_suggestion_check;
ALTER TABLE conflict_edges ADD CONSTRAINT conflict_edges_suggestion_check
    CHECK (suggestion IN (
        'allow','allow_with_warning','block_duplicate','block_conflict',
        'suggest_join','suggest_split','suggest_wait','suggest_supersede','coordinate'));

-- conflict_alerts.outcome is the announcement vocabulary, and becomes the event type suffix
-- (conflict.<outcome>). 'coordinating' is the new one: two efforts were introduced to each
-- other rather than one being refused.
ALTER TABLE conflict_alerts DROP CONSTRAINT IF EXISTS conflict_alerts_outcome_check;
ALTER TABLE conflict_alerts ADD CONSTRAINT conflict_alerts_outcome_check
    CHECK (outcome IN ('blocked','suggest_join','detected','coordinating'));
