package image

// LayoutStandard is the one value Manifest.Layout takes. An image of the
// Rust kernel is a root file system, with no boot code to lay out; the
// field stays so manifests and recipes keep their shape.
const LayoutStandard = ""
