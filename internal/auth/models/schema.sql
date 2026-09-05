-- Schema owned by the authentication service.
create schema if not exists auth;

-- Users known to the system, and the credentials they authenticate with.
create table if not exists auth.users (
    id bigint generated always as identity primary key,
    -- The public identifier. Tokens carry this as their subject, so that an
    -- internal sequence is never exposed to clients.
    uuid uuid not null unique,  -- noqa: RF04
    -- The unique constraint also provides the index that logins look
    -- the user up by.
    username varchar(150) not null unique,
    -- A PHC formatted hash, never a raw password.
    password_hash text not null,
    created_at timestamptz not null default now(),
    updated_at timestamptz not null default now(),
    deleted_at timestamptz,
    last_login timestamptz not null default now()
);
