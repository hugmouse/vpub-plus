module vpub

go 1.27.4

require (
	github.com/lib/pq v1.11.1
	github.com/microcosm-cc/bluemonday v1.0.27
	github.com/russross/blackfriday/v2 v2.1.0
	golang.org/x/crypto v0.59.0
)

require (
	github.com/aymerick/douceur v0.2.0 // indirect
	github.com/gorilla/css v1.0.1 // indirect
	golang.org/x/net v0.63.0 // indirect
)

replace github.com/russross/blackfriday/v2 => github.com/hugmouse/blackfriday-fork/v2 v2.1.1
