module github.com/ubgo/lath/actions

go 1.24

require (
	github.com/ubgo/lath/action v0.1.0
	github.com/ubgo/lath/kit v0.1.5
)

// Before actions is tagged: tag kit (the next patch, which classifies the
// newer docker "is using its referenced image" refusal) and require it here.
// No replace directives, deliberately: a replace would make the module
// uninstallable. Until action is tagged, `task check:contract` builds this
// module against the checkout through a temporary go.work.
