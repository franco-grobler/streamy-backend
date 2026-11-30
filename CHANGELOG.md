# Changelog

Every release's changes, from its conventional commits (`cliff.toml`).

## [1.0.0] - 2026-11-30

### Features

- Streamy as a modular monolith, deployable to Kubernetes (#2)
- **notifications,analytics:** Describe notification kinds and traffic sources as open sets (#22)
- **users:** Answer a viewer's restricted mode through the users contract (#24)
- **engagement:** Answer whether the caller subscribes to one channel (#23)
- **engagement:** Let the caller read whether history is paused (#27)
- **users:** Let a channel replace its avatar or banner alone (#31)
- **engagement:** Return each history entry's video with the list (#30)
- **engagement:** Return each subscription's channel with the list (#33)
- **notifications:** Read a channel's bell level with GET /channels/{id}/notification-subscription (#34)
- **users:** Answer the caller's own channel at GET /users/me/channel (#41)
- **auth:** **breaking:** Require the password to delete an account (#43)
- **video:** Let creators mark a video age-restricted, and apply restricted mode (#38)
- Let the migration Job take Argo CD's own hook annotation (#47)
- **search,notifications:** Apply restricted mode to search results and upload notifications (#40)
- **contracts:** Call and serve every port over gRPC (#49)
- **bus:** Carry events over NATS JetStream (#50)
- **authn:** Verify tokens against auth's published key set (#51)
- **service:** Run every module as a service of its own (#52)
- **gateway:** Route the public API to the service that owns each route
- Run the micro-services build under Compose
- Deploy the micro-services build with Helm
- **loadtest:** Hold fixed request rates, and cost each one (#58)
- **loadtest:** Same data in every run, and the whole bill (#59)
- **loadtest:** Export what the bill is made from (#60)
- **loadtest:** Run and judge a series of levels runs (#72)
- **loadtest:** Measure how long transcoding goes on after a run (#74)
- **loadtest:** Put the transcode drain in the levels' cost (#75)
- **loadtest:** Add youtube and hot-path request mixes (#80)
- **loadtest:** Source the youtube mix's ratings, comments and Zipf exponent (#81)
- **loadtest:** Make each service the hot path in turn (#83)
- **loadtest:** Report HPA ceilings and the bill without Fargate sizing (#86)

### Fixes

- **users:** Declare a profile's country and description nullable (#42)
- **rpc:** Let only the probe decide an open breaker, and run the move test on macOS (#57)
- **gateway:** Let a broken response break, and rotate service connections
- **gateway:** Retire service connections one at a time, as each ages
- **gateway:** Retire the connection that aged, spaced out
- Give Compose's PostgreSQL room for every service, and keep signing keys out of images
- Let Compose's PostgreSQL finish its first start before counting failures
- Hand the API's NodePort over when switching builds, and aim the in-cluster load test at either
- Make mode switches and long release names safe, and keep each service's failures its own
- Cap each stream so all thirteen fit JetStream's store
- Give auth's service the CPU a monolith replica gives Argon2id
- **loadtest:** Wait for the Gateway to drain after a reset (#61)
- **loadtest:** Give Garage a new volume at every reset (#62)
- **loadtest:** Wait for the new NATS and Garage pods at reset (#63)
- Sign only with keys every pod has loaded, and make the reset restart pods (#70)
- **loadtest:** Give the levels profile room for slow iterations, and count its drops per level (#71)
- **key-replacer:** Require what its test imports (#73)
- **loadtest:** Compare start data across the builds (#76)
- **loadtest:** Let a series switch away from the monolith, and check its start data (#77)
- **loadtest:** Leave the analytics rollup's windows out of the start-data compare (#78)
- **loadtest:** Fit every build's cost line over the shared range (#79)
- **loadtest:** Leave scheduled projections out of the start-data compare (#84)
- **loadtest:** Hot levels, collateral damage and the reset's HPA race (#85)

### Performance

- **pg:** Send each query with its arguments in one round trip (#67)
- **auth:** Sign tokens with P-256 keys (#66)
- **auth:** Hash passwords at OWASP's minimum Argon2id cost (#65)
- **transcode:** Encode a job's rungs and images in one FFmpeg pass (#64)
- Give each Go process a GOMAXPROCS of its CPU request (#68)

### Documentation

- **users:** Say that restricted mode is stored but not applied yet (#28)
- **engagement:** Say what an unavailable history entry tells the viewer (#39)
- Design the micro-services build (#48)
- State the stream cap's known limit next to it
- **loadtest:** Say the cost lines are fitted over the shared range (#82)

### Build

- Use go-api-gen v0.2.2 and drop the local replace (#8)

