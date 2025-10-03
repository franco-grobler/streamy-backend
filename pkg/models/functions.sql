-- Timestamp model auto-update updated_at field on update
create or replace function autoupdate_updated_at()
returns trigger as $$
BEGIN
    NEW.updated_at = NOW();
    RETURN NEW;
END;
$$ language plpgsql;
