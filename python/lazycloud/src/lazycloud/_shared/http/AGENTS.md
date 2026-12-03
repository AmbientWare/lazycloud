# HTTP models

`_shared.http` owns `HttpModel`, the shared error response and the client
manifest models. API models are generated, not written here.

- A wire payload is one `HttpModel` with `datetime`, closed enums, explicit
  byte encoding and validators for its invariants.
- A failure is an HTTP status with the shared error response. Status inside
  a stream event is domain data.
- Delete a model nothing consumes.
