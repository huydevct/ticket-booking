-- Runs once, when the postgres volume is created (docker-entrypoint-initdb.d).
-- Each service owns its own database; POSTGRES_DB (booking) is created by the image itself.
-- For an existing volume use: make db-create SERVICE=payment
CREATE DATABASE payment;
