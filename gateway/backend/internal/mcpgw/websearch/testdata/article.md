# Field Notes on Caching

A **cache** keeps *recent* results. It is used in [the docs](https://example.com/docs/cache?x=1) and on [an external site](https://example.org/ext). Jump to the top or act.

## Steps

- Measure the hit rate
- Pick a size
  - small
  - large

1. First
2. Second

Use `cache.Get(k)` first.
Then fall back.

```go
func main() {
	fmt.Println("hi")
}
```

> Cache invalidation is hard.

---

The end.
