module github.com/ubgo/lath/actions

go 1.24

require (
	github.com/ubgo/lath/action v0.1.0
	github.com/ubgo/lath/kit v0.1.5
)

// No replace directives, deliberately: a replace would make the module
// uninstallable. Until action is tagged, `task check:contract` builds this
// module against the checkout through a temporary go.work.
