/// <reference path="../pb_data/types.d.ts" />
migrate((app) => {
  const collection = app.findCollectionByNameOrId("pbc_2153001328")

  // update field
  collection.fields.addAt(5, new Field({
    "help": "",
    "hidden": false,
    "id": "select15371673",
    "maxSelect": 1,
    "name": "health_status",
    "presentable": false,
    "required": true,
    "system": false,
    "type": "select",
    "values": [
      "unknown",
      "healthy",
      "critical",
      "unhealthy",
      "blocked"
    ]
  }))

  return app.save(collection)
}, (app) => {
  const collection = app.findCollectionByNameOrId("pbc_2153001328")

  // update field
  collection.fields.addAt(5, new Field({
    "help": "",
    "hidden": false,
    "id": "select15371673",
    "maxSelect": 1,
    "name": "health_status",
    "presentable": false,
    "required": true,
    "system": false,
    "type": "select",
    "values": [
      "unknown",
      "healthy",
      "critical",
      "unhealthy"
    ]
  }))

  return app.save(collection)
})
