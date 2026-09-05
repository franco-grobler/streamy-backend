-- create schema "auth"
create schema if not exists auth;
-- create "users" table
create table if not exists auth.users (
    id bigint generated always as identity primary key,
    uuid uuid not null unique,  -- noqa: RF04
    username varchar(150) not null unique,
    password_hash text not null,
    created_at timestamptz not null default now(),
    updated_at timestamptz not null default now(),
    deleted_at timestamptz,
    last_login timestamptz not null default now()
);
