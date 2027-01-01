-- ChatGPT logins through "Sign in with ChatGPT" instead of the Codex CLI's client. OpenAI issues a client id per
-- login; a row without one is an old login and counts as none. account_id, plan, limits and limits_at are not used
-- any more, they stay so that the version before can still start
alter table ai_accounts add column client_id TEXT not null default '';
alter table ai_accounts add column subject TEXT not null default '';

-- The random name of this installation that OpenAI tells its logins by, made once
create table if not exists ai_host
(
    id   INTEGER not null primary key check (id = 1),
    name TEXT    not null
);
