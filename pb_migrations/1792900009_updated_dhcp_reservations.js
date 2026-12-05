/// <reference path="../pb_data/types.d.ts" />
migrate((app) => {
  const collection = app.findCollectionByNameOrId("pbc_3986314751")

  // make the IP address optional: a reservation without an IP only maps the
  // hostname to the MAC address
  collection.fields.getById("text1724086763").required = false

  // several reservations may have an empty IP address
  collection.indexes = collection.indexes.map((index) =>
    index.startsWith("CREATE UNIQUE INDEX `idx_dhcp_reservation_ip`")
      ? "CREATE UNIQUE INDEX `idx_dhcp_reservation_ip` ON `dhcp_reservations` (`ip_address`) WHERE `ip_address` != ''"
      : index
  )

  return app.save(collection)
}, (app) => {
  const collection = app.findCollectionByNameOrId("pbc_3986314751")

  // reservations without an IP address can't satisfy the required flag and
  // the full unique index, so remove them before reverting
  app.db().newQuery("DELETE FROM `dhcp_reservations` WHERE `ip_address` = ''").execute()

  collection.fields.getById("text1724086763").required = true

  collection.indexes = collection.indexes.map((index) =>
    index.startsWith("CREATE UNIQUE INDEX `idx_dhcp_reservation_ip`")
      ? "CREATE UNIQUE INDEX `idx_dhcp_reservation_ip` ON `dhcp_reservations` (`ip_address`)"
      : index
  )

  return app.save(collection)
})
