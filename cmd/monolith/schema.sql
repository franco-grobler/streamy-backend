-- atlas:import internal/auth/models/schema.sql

alter table auth.users
add constraint fk_user_profile
foreign key (id)
references user.user_profile (auth_id)
on delete cascade
on update cascade;
