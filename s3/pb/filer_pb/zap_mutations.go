package filer_pb

// ObjectMutation_REQUIRE_DIRECTORY is a native ZAP operation. The wire carries
// ObjectMutation.Type as a uint32, independent of protobuf enum descriptors.
// Reserve 4 in both filer.proto copies to prevent reuse. Put this guard first
// because legacy filers stop at unknown operations without rolling back writes.
const ObjectMutation_REQUIRE_DIRECTORY ObjectMutation_Type = 4
