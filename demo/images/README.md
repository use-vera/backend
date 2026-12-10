# Demo event pictures

Drop pictures here for `go run ./cmd/demoseed`. Name each one after a category, so the seeder can match it to events:

`music-1.jpg`, `music-2.jpg`, `nightlife-1.jpg`, `comedy-1.jpg`, `food-1.jpg`, `arts-culture-1.jpg`, `film-1.jpg`, `sports-1.jpg`, `tech-1.jpg`, `business-1.jpg`, `education-1.jpg`, `health-wellness-1.jpg`, `community-1.jpg`, `fashion-1.jpg`

Each event takes the next picture for its first category, cycling through what's there. An event with no matching picture gets the app's built-in poster. Use landscape photos you have the right to use (for example from Unsplash or Pexels); JPG, PNG, WebP or HEIC up to 15 MB. Files are uploaded to Cloudinary through v2's signed uploads, the same way the app uploads them.

To start over with new pictures (with the API running on port 8080):

```bash
go run ./cmd/demoseed -reset
```
