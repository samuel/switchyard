package pb

// Protocol version of this build, separate from the release version. The major changes
// only when the wire protocol breaks; the minor when it gains something.
const (
	ProtocolMajor = 1
	ProtocolMinor = 3
)

// Feature flags this build offers, so a newer client can avoid what an older daemon of
// the same major lacks.
const (
	FeatureDirEvents       = "dir-events"
	FeatureDownloadHandles = "download-handles"
	FeatureSubscribeReady  = "subscribe-ready" // subscriptions start with a Ready event
	FeatureListCache       = "list-cache"      // EngineService.ListDir and DirDelta events
)

// Features lists the feature flags this build offers.
func Features() []string {
	return []string{FeatureDirEvents, FeatureDownloadHandles, FeatureSubscribeReady, FeatureListCache}
}
