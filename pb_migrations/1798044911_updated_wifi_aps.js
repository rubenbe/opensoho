/// <reference path="../pb_data/types.d.ts" />
migrate((app) => {
  const collection = app.findCollectionByNameOrId("pbc_1850611088")

  // add field
  collection.fields.addAt(3, new Field({
    "autogeneratePattern": "",
    "help": "802.11r mobility domain (Optional)",
    "hidden": false,
    "id": "text3261342602",
    "max": 4,
    "min": 0,
    "name": "mobility_domain",
    "pattern": "^([0-9a-fA-F]{4})?$",
    "presentable": false,
    "primaryKey": false,
    "required": false,
    "system": false,
    "type": "text"
  }))

  return app.save(collection)
}, (app) => {
  const collection = app.findCollectionByNameOrId("pbc_1850611088")

  // remove field
  collection.fields.removeById("text3261342602")

  return app.save(collection)
})
