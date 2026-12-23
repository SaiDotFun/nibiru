;; A contract for tests. Its response to `execute` is the message itself, so
;; the caller decides which messages it sends.
(module
  (memory (export "memory") 8)
  (global $free (mut i32) (i32.const 4096))
  ;; Region { offset: 2048, capacity: 9, length: 9 }
  (data (i32.const 1024) "\00\08\00\00\09\00\00\00\09\00\00\00")
  (data (i32.const 2048) "{\22ok\22:{}}")

  (func (export "interface_version_8"))
  (func (export "allocate") (param $size i32) (result i32)
    (local $region i32)
    (local.set $region (global.get $free))
    (i32.store (local.get $region) (i32.add (local.get $region) (i32.const 12)))
    (i32.store offset=4 (local.get $region) (local.get $size))
    (i32.store offset=8 (local.get $region) (i32.const 0))
    (global.set $free (i32.add (local.get $region)
      (i32.and (i32.add (local.get $size) (i32.const 27)) (i32.const -16))))
    (local.get $region))
  (func (export "deallocate") (param i32))
  (func (export "instantiate") (param i32 i32 i32) (result i32) (i32.const 1024))
  (func (export "execute") (param i32 i32 i32) (result i32) (local.get 2)))
