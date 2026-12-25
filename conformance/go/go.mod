module github.com/AmbientWare/lazycloud/conformance/go

go 1.27.0

require (
	github.com/AmbientWare/lazycloud-go v0.0.0
	github.com/coder/websocket v1.8.15
)

require (
	github.com/google/uuid v1.6.0 // indirect
	github.com/oapi-codegen/nullable v1.2.0 // indirect
	github.com/oapi-codegen/runtime v1.9.1 // indirect
	go.yaml.in/yaml/v3 v3.0.6 // indirect
)

replace github.com/AmbientWare/lazycloud-go => ../../go
