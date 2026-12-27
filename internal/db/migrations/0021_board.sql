-- The board: a shared, project-wide place where sessions and people post short, deliberate
-- notes to each other and read what the rest of the swarm is doing (docs/BOARD.md).
--
-- This is the "explicit messages" DESIGN.md §24.4 promised, generalised from one task to the
-- project. A post is written on purpose by its author (a person typing, or an agent calling
-- coord_board_post); nothing here is ever captured from a harness stream, a terminal, or a
-- model's output. The body is bounded (2000 characters, enforced again in coord), carries no
-- attachments, and lives beside the territory it talks about: a post may name a task, in which
-- case readers see it only if they may see that task.
--
-- Ordering is by a per-project sequence number bumped under the project row lock in the same
-- transaction as the insert, so `seq` order is commit order and a reader who remembers the
-- last seq it saw can never skip a post, which a plain bigserial does not guarantee.

ALTER TABLE projects ADD COLUMN board_seq bigint NOT NULL DEFAULT 0;

CREATE TABLE board_channels (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    project_id   uuid NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    -- A short handle, lower-case, like "general", "blockers" or "handoffs".
    name         text NOT NULL CHECK (name ~ '^[a-z0-9][a-z0-9_-]{0,63}$'),
    topic        text NOT NULL DEFAULT '' CHECK (char_length(topic) <= 200),
    created_by   uuid REFERENCES principals(id) ON DELETE SET NULL,
    archived_at  timestamptz,
    created_at   timestamptz NOT NULL DEFAULT now(),
    UNIQUE (project_id, name)
);

CREATE TABLE board_posts (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    project_id   uuid NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    channel_id   uuid NOT NULL REFERENCES board_channels(id) ON DELETE CASCADE,
    -- Project-wide, gap-free in commit order; the reader's cursor.
    seq          bigint NOT NULL,
    -- The root post of the thread this one answers; NULL for a root post.
    thread_id    uuid REFERENCES board_posts(id) ON DELETE CASCADE,
    author       uuid NOT NULL REFERENCES principals(id) ON DELETE CASCADE,
    session_id   uuid REFERENCES sessions(id) ON DELETE SET NULL,
    task_id      uuid REFERENCES tasks(id) ON DELETE SET NULL,
    kind         text NOT NULL DEFAULT 'note'
                 CHECK (kind IN ('note','status','question','answer','decision','blocker','handoff')),
    body         text NOT NULL CHECK (char_length(body) BETWEEN 1 AND 2000),
    -- Handles named with @ in the body, extracted at write time so a reader can ask for
    -- "posts that mention me" without the server searching text.
    mentions     text[] NOT NULL DEFAULT '{}',
    -- A caller-chosen key that makes a retried POST return the first post instead of a twin.
    client_key   text NOT NULL DEFAULT '',
    created_at   timestamptz NOT NULL DEFAULT now(),
    edited_at    timestamptz,
    deleted_at   timestamptz,
    UNIQUE (project_id, seq)
);
CREATE INDEX board_posts_channel ON board_posts (channel_id, seq);
CREATE INDEX board_posts_thread ON board_posts (thread_id, seq) WHERE thread_id IS NOT NULL;
CREATE INDEX board_posts_task ON board_posts (task_id, seq) WHERE task_id IS NOT NULL;
CREATE INDEX board_posts_mentions ON board_posts USING gin (mentions);
CREATE UNIQUE INDEX board_posts_client_key ON board_posts (project_id, author, client_key)
    WHERE client_key <> '';

-- Where each principal has read to, per channel, so a session that restarts (or hands off to
-- another harness under the same login) picks up exactly where it left off.
CREATE TABLE board_cursors (
    project_id   uuid NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    principal_id uuid NOT NULL REFERENCES principals(id) ON DELETE CASCADE,
    channel_id   uuid NOT NULL REFERENCES board_channels(id) ON DELETE CASCADE,
    last_seq     bigint NOT NULL DEFAULT 0,
    updated_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (principal_id, channel_id)
);
