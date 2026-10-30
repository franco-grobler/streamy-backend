-- Tie each profile to its credential; see cmd/monolith/schema.sql.
alter table users.profiles
add constraint fk_profile_credential
foreign key (auth_id)
references auth.users (uuid)
on delete cascade;
