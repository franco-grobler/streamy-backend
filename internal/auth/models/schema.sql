-- atlas:import tenant/functions

create schema auth;

create table auth.user (
    id serial primary key,
    created_at timestamp with time zone default now(),
    updated_at timestamp with time zone default now(),
    deleted_at timestamp with time zone,
    uuid uuid default gen_random_uuid(),
    username varchar(155) not null unique,
    password_hash varchar(255),
    last_login timestamp
);

create table auth.anonymous_user (
    id serial primary key,
    created_at timestamp with time zone default now(),
    updated_at timestamp with time zone default now(),
    deleted_at timestamp with time zone,
    uuid uuid default gen_random_uuid(),
    last_login timestamp,
    session_id varchar(25) not null unique
);

-- Create the trigger
create or replace trigger autoupdate_users
before update on "auth.user"
for each row
execute function autoupdate_updated_at();

create trigger autoupdate_anon_users
before update on "auth.anonymous_user"
for each row
execute function autoupdate_updated_at();
