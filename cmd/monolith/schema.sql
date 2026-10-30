-- atlas:import internal/auth/models/schema.sql
-- atlas:import internal/users/models/schema.sql

-- The monolith overlay: integrity the monolith can afford because every
-- module's schema shares one database, and the micro-services build cannot.
-- It is confined to this file so the difference stays visible; see
-- docs/design/index.md. Applied by migrations/monolith, after every module.

-- A profile cannot outlive its credential. The constraint runs from users to
-- auth, not the other way, because registration creates the credential
-- first: a constraint on auth.users would refuse every new credential.
alter table users.profiles
add constraint fk_profile_credential
foreign key (auth_id)
references auth.users (uuid)
on delete cascade;
