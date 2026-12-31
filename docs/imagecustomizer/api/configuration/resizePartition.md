---
parent: Configuration
ancestor: Image Customizer
---

# resizePartition type

This is a preview feature.
Its API and behavior is subject to change.
You must enable this feature by specifying `resize-disk` in the
[previewFeatures](./config.md#previewfeatures-string) API.

Contains options for resizing a partition.

Added in v1.8.

## ref [[resizePartitionRef](./resizePartitionRef.md)]

The partition to target.

The following syntactic sugar is also supported:

- `last`: The last partition on the disk (according to the disk's physical
   layout, not the partition table ordering).

   Example:

   ```yaml
   previewFeatures:
   - resize-disk

   storage:
     resizeDisk:
       partitions:
       - ref: last
         freeSpace: 50G
   ```

Added in v1.8.

## freeSpace [string]

The minimum amount of free space the partition's filesystem should have.
If the filesystem already has sufficient free space, no changes are made.
Otherwise, the partition is expanded.

Note: This API is best-effort only. It doesn't try to account for any additional
filesystem overhead added by increasing the size of the filesystem. Changes to
FAT filesystems will be particularly inaccurate if the format (FAT12, FAT16,
FAT32) is changed to account for the new filesystem size.

Supported format: `<NUM>(K|M|G|T)`: A size in KiB (`K`), MiB (`M`), GiB (`G`),
or TiB (`T`). Must be a multiple of 1 MiB.

```yaml
previewFeatures:
- resize-disk

storage:
  resizeDisk:
    partitions:
    - ref: last
      freeSpace: 50G
```

Added in v1.8.

## size [string]

The new size of the partition

Shrinking the disk size is not supported.

Supported format: `<NUM>(K|M|G|T)`: A size in KiB (`K`), MiB (`M`), GiB (`G`),
or TiB (`T`). Must be a multiple of 1 MiB.

Example:

```yaml
previewFeatures:
- resize-disk

storage:
  resizeDisk:
    partitions:
    - ref: last
      size: 50G
```

Added in v1.8.
