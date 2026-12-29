module github.com/AmbientWare/lazycloud/conformance/go

go 1.27.0

require (
	github.com/AmbientWare/lazycloud-go v0.0.0
	github.com/coder/websocket v1.8.17
)

require (
	github.com/oapi-codegen/nullable v1.2.0 // indirect
	go.yaml.in/yaml/v3 v3.0.6 // indirect
)

replace github.com/AmbientWare/lazycloud-go => ../../go
