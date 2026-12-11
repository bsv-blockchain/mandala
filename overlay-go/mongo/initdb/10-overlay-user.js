// Creates the overlay's least-privilege MongoDB user: readWrite on
// <NODE_NAME>_lookup_services only, stored in admin (MONGO_URL uses
// authSource=admin). Root stays for administration.
//
// The mongo image runs this once, as root, when the mongo-data volume is first
// initialised. It is also the migration for a volume that predates
// authentication: on such a volume mongod starts with --auth and no users, and
// the localhost exception lets this script create the root user first:
//   docker compose exec mongodb mongosh --quiet /docker-entrypoint-initdb.d/10-overlay-user.js
// Re-running it is safe: existing users are left alone.
const env = process.env
for (const name of ['NODE_NAME', 'MONGO_INITDB_ROOT_USERNAME', 'MONGO_INITDB_ROOT_PASSWORD', 'MONGO_OVERLAY_USERNAME', 'MONGO_OVERLAY_PASSWORD']) {
  if (!env[name]) throw new Error(`mandala: ${name} is not set in the mongodb container`)
}
const admin = db.getSiblingDB('admin')
const status = admin.runCommand({ connectionStatus: 1 })
if (status.authInfo.authenticatedUsers.length === 0) {
  // Run by hand (docker compose exec): log in as root, or, on a volume with no
  // users at all, create root through the localhost exception first.
  try {
    admin.auth(env.MONGO_INITDB_ROOT_USERNAME, env.MONGO_INITDB_ROOT_PASSWORD)
  } catch (e) {
    admin.createUser({ user: env.MONGO_INITDB_ROOT_USERNAME, pwd: env.MONGO_INITDB_ROOT_PASSWORD, roles: ['root'] })
    admin.auth(env.MONGO_INITDB_ROOT_USERNAME, env.MONGO_INITDB_ROOT_PASSWORD)
    print(`mandala: created root user ${env.MONGO_INITDB_ROOT_USERNAME}`)
  }
}
const dbName = `${env.NODE_NAME}_lookup_services`
if (admin.getUser(env.MONGO_OVERLAY_USERNAME) == null) {
  admin.createUser({ user: env.MONGO_OVERLAY_USERNAME, pwd: env.MONGO_OVERLAY_PASSWORD, roles: [{ role: 'readWrite', db: dbName }] })
  print(`mandala: created overlay user ${env.MONGO_OVERLAY_USERNAME} (readWrite on ${dbName})`)
} else {
  print(`mandala: overlay user ${env.MONGO_OVERLAY_USERNAME} already exists; left unchanged`)
}
