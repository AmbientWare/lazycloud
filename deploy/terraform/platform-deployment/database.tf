# PlanetScale Postgres. Applying the branch creates the database when it
# does not exist, so this one resource is the database. The major version is
# pinned: an upgrade is a decision, not something an apply discovers.
resource "planetscale_postgres_branch" "main" {
  organization       = var.planetscale_organization
  database           = var.deployment
  name               = "main"
  major_version      = "18"
  cluster_size       = var.planetscale_cluster_size
  region             = var.planetscale_region
  deletion_protected = true

  # PS-10 defaults to 25 connections; database_url's comment budgets these.
  parameters = {
    pgconf = {
      max_connections = tostring(var.database_max_connections)
    }
  }
}

# The server migrates at start, so its role needs DDL: it inherits
# `postgres` (the API rejects the `pscale_*` names). The role owns the schema
# it migrated; replacing the role (`-replace` rotates its password) hands
# that schema to `postgres` instead of failing on or dropping the owned
# tables.
resource "planetscale_postgres_branch_role" "platform" {
  organization    = var.planetscale_organization
  database        = planetscale_postgres_branch.main.database
  branch          = planetscale_postgres_branch.main.name
  name            = "platform"
  inherited_roles = ["postgres"]
  successor       = "postgres"
}

locals {
  # Queries go through the branch's PgBouncer on 6432, which runs them on at
  # most its default_pool_size backends in transaction mode and carries
  # pgx's prepared statements (max_prepared_statements). LISTEN, the
  # migration, metering and leader locks keep state in their session, so
  # the session URL names Postgres directly on 5432. Budget at
  # pool_max_conns 4: PgBouncer's 20, plus a server's session pool and three
  # hijacked connections and a scheduler's, two of each, hold 34; a
  # rollout's surge server and an operator psql peak at 42 of 60.
  database_url         = local.database_url_on_port["6432"]
  database_session_url = local.database_url_on_port["5432"]
  database_url_on_port = { for port in ["5432", "6432"] : port => format(
    "postgres://%s:%s@%s:%s/%s?sslmode=verify-full&pool_max_conns=%d",
    urlencode(planetscale_postgres_branch_role.platform.username),
    urlencode(planetscale_postgres_branch_role.platform.password),
    planetscale_postgres_branch_role.platform.access_host_url,
    port,
    planetscale_postgres_branch_role.platform.database_name,
    var.database_pool_max_connections,
  ) }
}
