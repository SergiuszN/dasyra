-- The ChatGPT login of a provider that runs on a subscription instead of a key. Times are unix seconds.
-- The refresh token rotates: refreshing_until is the claim of the one process that refreshes it
create table if not exists ai_accounts
(
    provider_id      INTEGER not null primary key,
    access_token     TEXT    not null,
    refresh_token    TEXT    not null,
    account_id       TEXT    not null default '',
    email            TEXT    not null default '',
    plan             TEXT    not null default '',
    expires_at       INTEGER not null,
    revoked          TEXT    not null default '',
    refreshing_until INTEGER not null default 0,
    limits           TEXT    not null default '[]',
    limits_at        INTEGER not null default 0
);

-- Calls a subscription covers: they cost nothing and need no price
alter table ai_usage add column subscription INTEGER not null default 0;
