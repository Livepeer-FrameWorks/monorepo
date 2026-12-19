// AUTO-GENERATED from pkg/graphql/operations/ — do not edit
// Re-generate: ./scripts/generate-swift-gql.sh
// swiftlint:disable all

enum GQL {

  // MARK: - fragments

  static let AuthErrorFields = """
  fragment AuthErrorFields on AuthError {
    __typename
    message
    code
  }
  """

  static let AuthSessionFields = """
  fragment AuthSessionFields on AuthSession {
    id
    clientKind
    clientId
    authMethod
    label
    clientVersion
    ipAddress
    location
    createdAt
    lastActiveAt
    expiresAt
    current
  }
  """

  static let BillingTierFields = """
  fragment BillingTierFields on BillingTier {
    id
    tierName
    tierLevel
    displayName
    description
    basePrice
    currency
    billingPeriod
    supportLevel
    slaLevel
    meteringEnabled
    isEnterprise
    features {
      supportLevel
      sla
      processingCustomizable
    }
    pricingRules {
      meter
      model
      currency
      includedQuantity
      unitPrice
      configJson
    }
    entitlements {
      key
      value
    }
  }
  """

  static let BootstrapTokenFields = """
  # All fields available on BootstrapToken type
  fragment BootstrapTokenFields on BootstrapToken {
    id
    name
    token
    kind
    clusterId
    expectedIp
    metadata
    usageLimit
    usageCount
    expiresAt
    usedAt
    createdBy
    createdAt
  }
  """

  static let ClipFields = """
  # All fields available on the Clip type
  fragment ClipFields on Clip {
    id
    clipHash
    playbackId
    streamId
    sourceStreamId
    title
    description
    startTime
    duration
    nodeId
    storagePath
    sizeBytes
    status
    processingWaitReason
    createdAt
    updatedAt
    clipMode
    requestedParams
    storageLocation
    syncStatus
    hasLocalCopy
    isSynced
    isFinalized
    expiresAt
    thumbnailAssets {
      posterUrl
      spriteVttUrl
      spriteJpgUrl
      assetKey
    }
  }
  """

  static let ClusterCapacityFields = """
  fragment ClusterCapacityFields on ClusterCapacity {
    egressBudgetBytesPerSec
    ingressBudgetBytesPerSec
    egressUsableBytesPerSec
    ingressUsableBytesPerSec
    defaultBudgetNodes
  }
  """

  static let ClusterFields = """
  # All fields available on Cluster type (excludes nodesConnection edge)
  fragment ClusterFields on Cluster {
    id
    clusterId
    clusterName
    clusterType
    deploymentModel
    baseUrl
    databaseUrl
    periscopeUrl
    kafkaBrokers
    maxConcurrentStreams
    maxConcurrentViewers
    capacity {
      ...ClusterCapacityFields
    }
    healthStatus
    isActive
    isDefaultCluster
    isPlatformOfficial
    regionId
    isSubscribed
    createdAt
    updatedAt
    ownerTenantId
    visibility
    pricingModel
    monthlyPriceCents
    requiresApproval
    shortDescription
  }
  """

  static let DVRRequestFields = """
  # All fields available on DVRRequest type
  fragment DVRRequestFields on DVRRequest {
    id
    dvrHash
    playbackId
    streamId
    sourceStreamId
    title
    createdAt
    updatedAt
    expiresAt
    storageNodeId
    status
    startedAt
    endedAt
    durationSeconds
    sizeBytes
    manifestPath
    errorMessage
    storageLocation
    syncStatus
    hasLocalCopy
    isSynced
    isFinalized
    thumbnailAssets {
      posterUrl
      spriteVttUrl
      spriteJpgUrl
      assetKey
    }
  }
  """

  static let DeleteSuccessFields = """
  fragment DeleteSuccessFields on DeleteSuccess {
    __typename
    success
    deletedId
    pending
  }
  """

  static let EventArtifactFields = """
  # Public identifiers of the clip, recording, or upload a media event names
  fragment EventArtifactFields on EventArtifact {
    artifactId
    kind
    streamId
    playbackId
  }
  """

  static let IncidentFields = """
  fragment IncidentFields on Incident {
    id
    scope
    tenantId
    clusterId
    region
    alertname
    severity
    status
    resolution
    title
    summary
    firingAlertCount
    startedAt
    lastAlertAt
    acknowledgedAt
    acknowledgedBy
    assignedTo
    resolvedAt
    resolvedBy
    createdAt
    updatedAt
  }
  """

  static let LiveUsageSummaryFields = """
  fragment LiveUsageSummaryFields on LiveUsageSummary {
    periodStart
    periodEnd
    # Core metrics
    streamHours
    egressGb
    peakBandwidthMbps
    displayStorageGb
    # Per-codec breakdown: Livepeer
    livepeerH264Seconds
    livepeerVp9Seconds
    livepeerAv1Seconds
    livepeerHevcSeconds
    # Per-codec breakdown: Native AV
    nativeAvH264Seconds
    nativeAvVp9Seconds
    nativeAvAv1Seconds
    nativeAvHevcSeconds
    nativeAvAacSeconds
    nativeAvOpusSeconds
    # Viewer metrics
    totalStreams
    totalViewers
    viewerHours
    maxViewers
    uniqueUsers
    # Segment/stream counts
    livepeerSegmentCount
    livepeerUniqueStreams
    nativeAvSegmentCount
    nativeAvUniqueStreams
    # Geo enrichment
    uniqueCountries
    uniqueCities
    geoBreakdown {
      countryCode
      viewerCount
      viewerHours
      egressGb
    }
    # Storage lifecycle - artifact counts
    clipsCreated
    clipsDeleted
    dvrCreated
    dvrDeleted
    vodCreated
    vodDeleted
    # Storage - hot (bytes)
    clipBytes
    dvrBytes
    vodBytes
    # Storage - cold/frozen (bytes)
    frozenClipBytes
    frozenDvrBytes
    frozenVodBytes
    # Point-in-time artifacts currently synced to S3
    syncedArtifactCount
    syncedArtifactBytes
  }
  """

  static let LivepeerAmountFields = """
  fragment LivepeerAmountFields on LivepeerAmount {
    numerator
    denominator
    currency
    unit
  }
  """

  static let LivepeerCohortFields = """
  fragment LivepeerCohortFields on LivepeerCohort {
    bucket
    kind
    resourceId
    ip
    region
    workload
    profileKey
    samples
    successes
    failures
    qualifiedSamples
    p50Ms
    p95Ms
    p99Ms
    durationSamples
    p95DurationRatio
    retries
    fallbacks
    deadlineMisses
    allProfiles
  }
  """

  static let LivepeerLocationFields = """
  fragment LivepeerLocationFields on LivepeerLocation {
    latitude
    longitude
    known
    source
    country
    city
  }
  """

  static let LivepeerNetworkFields = """
  fragment LivepeerNetworkFields on LivepeerNetwork {
    historyStatus
    inventory {
      generatedAt
      provider
      network
      environment
      resources {
        ...LivepeerResourceFields
      }
      endpoints {
        id
        resource {
          ...LivepeerResourceFields
        }
        ip
        authority
        location {
          ...LivepeerLocationFields
        }
        firstSeen
        dnsSeen
        lastCheck
        lastSuccess
        nextCheck
        failureStreak
        cadenceSeconds
        status
        referenced
        price {
          ...LivepeerPriceQuoteFields
        }
        capabilities
        hardware
      }
      observers {
        id
        kind
        region
        location {
          ...LivepeerLocationFields
        }
        lastSeen
        collectionStatus
        locationUpdatedAt
      }
    }
    history {
      generatedAt
      start
      end
      intervalSeconds
      rolledUp
      truncated
      cohorts {
        ...LivepeerCohortFields
      }
      summaries {
        ...LivepeerCohortFields
      }
      resourceSummaries {
        ...LivepeerCohortFields
      }
      observations {
        eventId
        timestamp
        region
        producerKind
        kind
        resourceId
        uri
        ip
        workload
        profileKey
        success
        qualifying
        failureKind
        disposition
        latencyMs
        sourceDurationMs
        responseHeadersMs
        responseBodyMs
        attempts
        fallbackCount
        deadlineExceeded
        cadenceSeconds
        price {
          ...LivepeerPriceQuoteFields
        }
        work {
          version
          requestDispatched
          returnedPixelsKnown
          returnedPixels
          acceptedPixels
          acceptedRenditions
          serviceCharge {
            ...LivepeerAmountFields
          }
          ticketCreditSent {
            ...LivepeerAmountFields
          }
          ticketsSent
        }
      }
      work {
        scope
        start
        end
        intervalSeconds
        truncated
        ticketCreditTruncated
        summaries {
          resourceId
          ip
          region
          profileKey
          accountedAttempts
          unaccountedSamples
          dispatchedAttempts
          dispatchedSourceMs
          returnedAttempts
          returnedPixels
          acceptedSegments
          acceptedSourceMs
          acceptedPixels
          acceptedRenditionMs
          serviceChargeSamples
          serviceCharge {
            ...LivepeerAmountFields
          }
          ticketCreditSamples
          ticketCreditSent {
            ...LivepeerAmountFields
          }
          ticketCreditIncomplete
          ticketsSent
          dispatchedDurationSamples
          acceptedDurationSamples
          acceptedOutputSamples
        }
      }
    }
  }
  """

  static let LivepeerPriceQuoteFields = """
  fragment LivepeerPriceQuoteFields on LivepeerPriceQuote {
    numerator
    denominator
    currency
    unit
    capability
    observedAt
  }
  """

  static let LivepeerResourceFields = """
  fragment LivepeerResourceFields on LivepeerResource {
    id
    uri
    active
    catalogSource
    catalogSeen
    economics {
      totalStake
      rewardCutPpm
      feeSharePpm
      lastRewardRound
      currentRound
      block
    }
  }
  """

  static let MediaCapacityConsentChangeFields = """
  fragment MediaCapacityConsentChangeFields on MediaCapacityConsentChange {
    clusterId
    idempotencyKey
    revision
    digest
    createdAt
    rollout {
      ...MediaPlacementRolloutFields
    }
  }
  """

  static let MediaPlacementCandidateFields = """
  fragment MediaPlacementCandidateFields on MediaPlacementCandidateExplanation {
    clusterId
    clusterName
    region
    nodeId
    groupId
    reason
    distanceKm
    requiresSourcePull
    price {
      amountMicros
      currency
      unit
      revision
      expiresAt
    }
  }
  """

  static let MediaPlacementChangeFields = """
  fragment MediaPlacementChangeFields on MediaPlacementChange {
    scope {
      kind
      streamId
    }
    idempotencyKey
    revision
    parentRevision
    digest
    createdAt
    rollout {
      ...MediaPlacementRolloutFields
    }
  }
  """

  static let MediaPlacementErrorFields = """
  fragment MediaPlacementErrorFields on MediaPlacementError {
    code
    message
    fields {
      path
      groupId
      message
    }
    currentRevision
    conflictParentRevision: parentRevision
    retryAfterSeconds
  }
  """

  static let MediaPlacementGroupFields = """
  fragment MediaPlacementGroupFields on MediaPlacementGroup {
    id
    match {
      ...MediaPlacementSelectorFields
    }
    order
    spillover
    maxDistanceKm
    geoHoleDistanceKm
    minImprovementKm
    priceCurrency
    priceUnit
  }
  """

  static let MediaPlacementRolloutFields = """
  fragment MediaPlacementRolloutFields on MediaPlacementRollout {
    status
    requiredRecipients
    appliedRecipients
    existingSessionsRetained
    updatedAt
    pendingRecipients {
      id
      name
      status
      reason
      authorityExpiresAt
    }
  }
  """

  static let MediaPlacementRulesFields = """
  fragment MediaPlacementRulesFields on MediaPlacementRules {
    schemaVersion
    constraints {
      allow {
        any {
          ...MediaPlacementSelectorFields
        }
      }
      deny {
        ...MediaPlacementSelectorFields
      }
    }
    preferences {
      groups {
        ...MediaPlacementGroupFields
      }
    }
  }
  """

  static let MediaPlacementSelectorFields = """
  fragment MediaPlacementSelectorFields on MediaPlacementSelector {
    clusterIds
    nodeIds
    ownerIds
    regions
    classes
    charging
  }
  """

  static let NodeCapacityFields = """
  fragment NodeCapacityFields on NodeCapacity {
    egressBudgetBytesPerSec
    ingressBudgetBytesPerSec
    egressSource
    ingressSource
    revision
    updatedAt
    appliedRevision
  }
  """

  static let NodeCoreFields = """
  fragment NodeCoreFields on InfrastructureNode {
    id
    nodeId
    nodeName
    clusterId
    nodeType
    region
    externalIp
    internalIp
    wireguardIp
    wireguardPublicKey
    availabilityZone
    cpuCores
    memoryGb
    diskGb
    lastHeartbeat
    createdAt
    updatedAt
    tags
    metadata
    # Real-time state from live_nodes (ClickHouse ReplacingMergeTree)
    liveState {
      nodeId
      cpuPercent
      ramUsedBytes
      ramTotalBytes
      diskUsedBytes
      diskTotalBytes
      upSpeed
      downSpeed
      activeStreams
      isHealthy
      location
      updatedAt
    }
  }
  """

  static let NodeListFields = """
  fragment NodeListFields on InfrastructureNode {
    id
    nodeId
    nodeName
    clusterId
    nodeType
    region
    externalIp
    internalIp
    latitude
    longitude
    cpuCores
    memoryGb
    diskGb
    lastHeartbeat
    tags
    liveState {
      cpuPercent
      ramUsedBytes
      ramTotalBytes
      isHealthy
      activeStreams
      updatedAt
      diskUsedBytes
      diskTotalBytes
      location
    }
  }
  """

  static let NotFoundErrorFields = """
  fragment NotFoundErrorFields on NotFoundError {
    __typename
    message
    code
    resourceType
    resourceId
  }
  """

  static let OrchestratorInstanceFields = """
  fragment OrchestratorInstanceFields on OrchestratorInstance {
    __typename
    tenantId
    orchAddr
    resolvedIp
    canonicalUrl
    advertisedNodeUrls
    capabilities
    pricePerUnitEth
    pixelsPerUnit
    capabilityPrices {
      capability
      pricePerUnitEth
      pixelsPerUnit
    }
    hardware
    source
    lastSeen
    updatedAt
  }
  """

  static let OrchestratorListFields = """
  fragment OrchestratorListFields on Orchestrator {
    __typename
    tenantId
    orchAddr
    lastSeen
    updatedAt
  }
  """

  static let OrchestratorVantageFields = """
  fragment OrchestratorVantageFields on OrchestratorVantage {
    __typename
    tenantId
    gatewayId
    gatewayRegion
    orchAddr
    resolvedIp
    latitude
    longitude
    city
    countryCode
    geoSource
    geoResolvedAt
    latestLatencyMs
    score
    dialedRecently
    lastSeen
  }
  """

  static let PageInfoFields = """
  fragment PageInfoFields on PageInfo {
    hasNextPage
    hasPreviousPage
    startCursor
    endCursor
  }
  """

  static let PlaybackMetadataFields = """
  # All fields available on PlaybackMetadata type
  fragment PlaybackMetadataFields on PlaybackMetadata {
    status
    isLive
    viewers
    bufferState
    tracks {
      type
      codec
      bitrateKbps
      width
      height
      channels
      sampleRate
    }
    protocolHints
    instances {
      nodeId
      viewers
      bufferState
      bytesUp
      bytesDown
      totalConnections
      inputs
      lastUpdate
    }
    dvrStatus
    dvrSourceUri
    contentId
    contentType
    title
    description
    durationSeconds
    recordingSizeBytes
    clipSource
    createdAt
    telemetryToken
    thumbnailAssets {
      posterUrl
      spriteVttUrl
      spriteJpgUrl
      assetKey
    }
  }
  """

  static let PlaybackPolicyFields = """
  fragment PlaybackPolicyFields on PlaybackPolicy {
    type
    jwt {
      allowedKids
      requiredAudience
      requiredClaimsJson {
        name
        jsonValue
      }
    }
    webhook {
      url
      timeoutMs
      secretMasked
      context
    }
    allowedOrigins
  }
  """

  static let PushTargetFields = """
  fragment PushTargetFields on PushTarget {
    id
    streamId
    platform
    name
    videoChoice
    targetUri
    isEnabled
    status
    reasonCode
    lastError
    lastPushedAt
    createdAt
  }
  """

  static let RateLimitErrorFields = """
  fragment RateLimitErrorFields on RateLimitError {
    __typename
    message
    code
    retryAfter
  }
  """

  static let SecurityActivityFields = """
  fragment SecurityActivityFields on SecurityActivityEvent {
    id
    kind
    timestamp
    authMethod
    sessionId
    reason
  }
  """

  static let SigningKeyFields = """
  fragment SigningKeyFields on SigningKey {
    id
    kid
    name
    algorithm
    publicKeyPem
    status
    createdAt
    lastUsedAt
    revokedAt
  }
  """

  static let StreamCoreFields = """
  fragment StreamCoreFields on Stream {
    id
    streamId
    name
    description
    streamKey
    playbackId
    record
    transcodeLadder
    liveVideoAbr
    ingestMode
    ingest {
      state
      isLive
      sessionId
      connectedAt
      liveSince
      endedAt
      resumableUntil
    }
    pullSource {
      sourceUriRedacted
      enabled
      class
    }
    managedSource {
      sourceKind
      alwaysOn
      placementCount
    }
    sourceLocation {
      mode
      clusters {
        clusterId
        nodeIds
      }
      avoidNodeIds
    }
    thumbnailAssets {
      posterUrl
      spriteVttUrl
      spriteJpgUrl
      assetKey
    }
    dvrChapterMode
    dvrChapterIntervalSeconds
    monitoring
    retentionOverrides {
      streamId
      dvrRetentionDaysOverride
      clipRetentionDaysOverride
    }
    createdAt
    updatedAt
  }
  """

  static let StreamHealthFields = """
  # All fields available on StreamHealthMetric type
  fragment StreamHealthFields on StreamHealthMetric {
    timestamp
    streamId
    nodeId
    issuesDescription
    hasIssues
    bitrate
    fps
    width
    height
    codec
    qualityTier
    gopSize
    bufferState
    bufferHealth
    bufferSize
  }
  """

  static let StreamMetricsFields = """
  fragment StreamMetricsFields on StreamMetrics {
    status
    isLive
    currentViewers
    startedAt
    updatedAt
    nodeId
    trackCount
    totalInputs
    uploadedBytes
    downloadedBytes
    viewerSeconds
    packetsSent
    packetsLost
    packetsRetransmitted
    bufferState
    qualityTier
    primaryWidth
    primaryHeight
    primaryFps
    primaryCodec
    primaryBitrate
    hasIssues
    issuesDescription
  }
  """

  static let StreamMetricsListFields = """
  fragment StreamMetricsListFields on StreamMetrics {
    status
    isLive
    currentViewers
    bufferState
    qualityTier
    primaryWidth
    primaryHeight
    primaryFps
    primaryCodec
    primaryBitrate
    startedAt
  }
  """

  static let ValidationErrorFields = """
  fragment ValidationErrorFields on ValidationError {
    __typename
    message
    code
    field
    constraint
  }
  """

  static let ViewerEndpointFields = """
  # All fields available on ViewerEndpoint type
  fragment ViewerEndpointFields on ViewerEndpoint {
    nodeId
    baseUrl
    protocol
    url
    geoDistance
    loadScore
    outputs
  }
  """

  static let WebhookDeliveryAttemptFields = """
  fragment WebhookDeliveryAttemptFields on WebhookDeliveryAttempt {
    id
    attemptNumber
    statusCode
    errorClass
    latencyMs
    responseExcerpt
    attemptedAt
  }
  """

  static let WebhookDeliveryFields = """
  fragment WebhookDeliveryFields on WebhookDelivery {
    id
    endpointId
    eventId
    eventType
    kind
    status
    attempts
    nextAttemptAt
    lastStatusCode
    lastErrorClass
    deliveredAt
    replayCount
    lastReplayedAt
    createdAt
    updatedAt
  }
  """

  static let WebhookEndpointFields = """
  fragment WebhookEndpointFields on WebhookEndpoint {
    id
    url
    description
    eventTypes
    apiVersion
    status
    disabledReason
    disabledAt
    consecutiveFailures
    failingSince
    lastSuccessAt
    lastFailureAt
    previousSecretExpiresAt
    createdAt
    updatedAt
  }
  """

  // MARK: - queries

  static let DVRChapter = """
  # Retrieve chapter metadata for a single chapter in a DVR recording.
  # Chapter playback uses the chapter artifact's playbackId via the
  # normal VOD playback path; this query exposes range + state.
  query DVRChapter(
    $dvrId: ID!
    $mode: DVRChapterMode
    $intervalSeconds: Int
    $startMs: Float!
    $endMs: Float!
  ) {
    dvrChapter(
      dvrId: $dvrId
      mode: $mode
      intervalSeconds: $intervalSeconds
      startMs: $startMs
      endMs: $endMs
    ) {
      chapterId
      state
      playbackId
      isCurrent
      hasGaps
      segmentCount
      wallClockStartUnixMs
      wallClockEndUnixMs
      playableNow
      lastFailureReason
    }
  }
  """

  static let DVRChapters = """
  # List chapters for a DVR recording, paginated for unbounded artifact lifetime.
  query DVRChapters(
    $dvrId: ID!
    $mode: DVRChapterMode
    $intervalSeconds: Int
    $rangeStartMs: Float
    $rangeEndMs: Float
    $pageSize: Int
    $pageToken: String
  ) {
    dvrChapters(
      dvrId: $dvrId
      mode: $mode
      intervalSeconds: $intervalSeconds
      rangeStartMs: $rangeStartMs
      rangeEndMs: $rangeEndMs
      pageSize: $pageSize
      pageToken: $pageToken
    ) {
      chapters {
        chapterId
        mode
        intervalSeconds
        startMs
        endMs
        isCurrent
        state
        playbackId
        hasGaps
        segmentCount
        lastFailureReason
      }
      nextPageToken
    }
  }
  """

  static let GetAPITokensConnection = """
  # Fetch paginated list of developer API tokens with permissions and usage timestamps
  query GetAPITokensConnection($first: Int = 50, $after: String) {
    developerTokensConnection(page: { first: $first, after: $after }) {
      edges {
        cursor
        node {
          id
          tokenName
          permissions
          status
          lastUsedAt
          expiresAt
          createdAt
        }
      }
      pageInfo {
        hasNextPage
        hasPreviousPage
        startCursor
        endCursor
      }
      totalCount
    }
  }
  """

  static let GetAPIUsageConnection = """
  query GetAPIUsageConnection(
    $timeRange: TimeRangeInput
    $authType: String
    $operationType: String
    $first: Int = 50
  ) {
    analytics {
      usage {
        api {
          apiUsageConnection(
            page: { first: $first }
            authType: $authType
            operationType: $operationType
            timeRange: $timeRange
          ) {
            edges {
              cursor
              node {
                id
                timestamp
                authType
                operationType
                operationName
                requestCount
                errorCount
                totalDurationMs
                totalComplexity
                uniqueUsers
                uniqueTokens
              }
            }
            pageInfo {
              hasNextPage
              hasPreviousPage
              startCursor
              endCursor
            }
            totalCount
            summaries {
              date
              authType
              totalRequests
              totalErrors
              avgDurationMs
              totalComplexity
              uniqueUsers
              uniqueTokens
            }
            operationSummaries {
              operationType
              totalRequests
              totalErrors
              uniqueOperations
              avgDurationMs
              totalComplexity
            }
          }
        }
      }
    }
  }
  """

  static let GetAccountVerification = """
  query GetAccountVerification {
    accountVerification {
      verified
      method
      verifiedAt
      cardBrand
      cardLast4
      onHold
      lastRefusal
      lastRefusalMessage
      lastRefusalAt
    }
  }
  """

  static let GetArtifactEventsConnection = """
  # Fetch artifact lifecycle events (clip/dvr/vod)
  query GetArtifactEventsConnection(
    $streamId: ID
    $contentType: String
    $stage: String
    $timeRange: TimeRangeInput
    $first: Int = 50
    $after: String
  ) {
    analytics {
      lifecycle {
        artifactEventsConnection(
          streamId: $streamId
          contentType: $contentType
          stage: $stage
          timeRange: $timeRange
          page: { first: $first, after: $after }
        ) {
          edges {
            cursor
            node {
              id
              timestamp
              contentType
              playbackId
              stage
              percent
              message
            }
          }
          pageInfo {
            hasNextPage
            endCursor
          }
          totalCount
        }
      }
    }
  }
  """

  static let GetArtifactNodeCopies = """
  query GetArtifactNodeCopies($artifactHash: String!) {
    analytics {
      health {
        artifactNodeCopies(artifactHash: $artifactHash) {
          truncated
          copies {
            nodeId
            nodeName
            clusterId
            region
            latitude
            longitude
            role
            isComplete
            sizeBytes
            updatedAt
          }
        }
      }
    }
  }
  """

  static let GetArtifactStatesConnection = """
  # Fetch paginated artifact lifecycle states for DVR/clip processing
  # Returns real-time status, progress, and storage paths for ongoing artifact operations
  query GetArtifactStatesConnection(
    $streamId: ID
    $contentType: String
    $stage: String
    $first: Int = 100
    $after: String
  ) {
    analytics {
      lifecycle {
        artifactStatesConnection(
          streamId: $streamId
          contentType: $contentType
          stage: $stage
          page: { first: $first, after: $after }
        ) {
          edges {
            cursor
            node {
              streamId
              contentType
              playbackId
              stage
              progressPercent
              errorMessage
              requestedAt
              startedAt
              completedAt
              clipStartUnix
              clipStopUnix
              segmentCount
              manifestPath
              filePath
              s3Url
              sizeBytes
              processingNodeId
            }
          }
          pageInfo {
            hasNextPage
            hasPreviousPage
            startCursor
            endCursor
          }
          totalCount
        }
      }
    }
  }
  """

  static let GetAuthSessions = """
  query GetAuthSessions($first: Int, $after: String) {
    authSessionsConnection(first: $first, after: $after) {
      nodes {
        ...AuthSessionFields
      }
      pageInfo {
        startCursor
        endCursor
        hasNextPage
        hasPreviousPage
      }
      totalCount
    }
  }
  """

  static let GetAutomaticTopup = """
  query GetAutomaticTopup {
    automaticTopup {
      enabled
      thresholdEurCents
      netAmountMinor
      monthlyGrossLimitMinor
      currency
      pausedReason
      monthlyReservedOrSpentMinor
      available
      unavailableReason
      consentVersion
      revision
    }
  }
  """

  static let GetBalanceTransactions = """
  query GetBalanceTransactions($page: ConnectionInput, $transactionType: String) {
    balanceTransactionsConnection(page: $page, transactionType: $transactionType) {
      nodes {
        id
        amountCents
        balanceAfterCents
        transactionType
        description
        createdAt
      }
      pageInfo {
        hasNextPage
        hasPreviousPage
        startCursor
        endCursor
      }
      totalCount
    }
  }
  """

  static let GetBillingDetails = """
  query GetBillingDetails {
    billingDetails {
      customerType
      email
      name
      company
      vatNumber
      address {
        street
        city
        state
        postalCode
        country
      }
      isComplete
      taxReviewRequired
      updatedAt
      presentmentCurrency
    }
  }
  """

  static let GetBillingLifecycle = """
  # Fetch the plan lifecycle: the base fee paid after any FrameWorks arrangement,
  # the arrangement's terms, a scheduled move to Free and how far a scheduled
  # downgrade has progressed.
  query GetBillingLifecycle {
    billingLifecycle {
      billingStatus
      collectionReady
      collectionProvider
      effectiveBasePrice
      operatorGrant {
        basePrice
        waiveUsage
        collection
        expiresAt
        fallbackTierName
        fallbackTierDisplayName
      }
      freeFallback {
        reason
        at
        stage
        providerCancelled
      }
      pendingTier {
        id
        displayName
      }
      pendingEffectiveAt
      pendingReason
      pendingTierState
      downgradeEffectiveAt
      freeMoveFinalAt
    }
  }
  """

  static let GetBillingStatus = """
  # Fetch billing status, live usage, and the current invoice preview.
  query GetBillingStatus {
    billingStatus {
      billingStatus
      currency
      paymentMethods
      collectionReady
      collectionProvider
      setupProviders
      recentPayments {
        id
        invoiceId
        method
        amount
        currency
        status
        confirmedAt
        createdAt
        updatedAt
        conversion {
          originalAmountCents
          originalCurrency
          eurAmountCents
          unitsPerEur
          source
          referenceDate
        }
      }
      nextBillingDate
      trialEndsAt
      outstandingAmount
      currentTier {
        ...BillingTierFields
      }
      subscription {
        automaticPrepaidUsage
        id
        tenantId
        tierId
        status
        billingEmail
        billingModel
        startedAt
        trialEndsAt
        nextBillingDate
        cancelledAt
        customFeatures {
          supportLevel
          processingCustomizable
        }
        pricingOverrides {
          meter
          model
          currency
          includedQuantity
          unitPrice
          configJson
        }
        entitlementOverrides {
          key
          value
        }
        paymentMethod
        pendingTier {
          id
          tierName
          displayName
          tierLevel
        }
        pendingEffectiveAt
        pendingReason
        presentmentCurrency
        planChoiceVersion
        createdAt
        updatedAt
      }
      liveUsage {
        ...LiveUsageSummaryFields
      }
      invoicePreview {
        id
        status
        amount
        baseAmount
        meteredAmount
        grossMeteredAmount
        prepaidCreditApplied
        currency
        dueDate
        periodStart
        periodEnd
        lineItems {
          lineKey
          meter
          unit
          dimensions
          description
          quantity
          includedQuantity
          billableQuantity
          unitPrice
          total
          currency
          clusterId
          clusterName
          clusterKind
          pricingSource
          pricingLabel
        }
      }
    }
  }
  """

  static let GetBillingTiers = """
  # Fetch all available billing tiers with pricing rules and entitlements
  query GetBillingTiers {
    billingTiers {
      id
      tierName
      tierLevel
      displayName
      description
      basePrice
      currency
      billingPeriod
      features {
        supportLevel
        sla
        processingCustomizable
      }
      pricingRules {
        meter
        model
        currency
        includedQuantity
        unitPrice
        configJson
      }
      entitlements {
        key
        value
      }
      supportLevel
      slaLevel
      meteringEnabled
      isEnterprise
    }
  }
  """

  static let GetCapabilities = """
  # Fetch the enforced gates for the current tenant and its entitled clusters
  query GetCapabilities {
    capabilities {
      observedAt
      tenant {
        platformOperator
        recordingRetention {
          capped
          maxDays
        }
        processingCustomizable
        customSubdomain
        customDomain
      }
      clusters {
        clusterId
        clusterName
        role
        accessLevel
        media {
          ingest
          playback
          storage
          processing
        }
      }
    }
  }
  """

  static let GetClientQoeSummary = """
  # Pre-aggregated client QoE summary for dashboard views
  query GetClientQoeSummary($streamId: ID, $timeRange: TimeRangeInput) {
    analytics {
      health {
        clientQoeSummary(streamId: $streamId, timeRange: $timeRange) {
          avgPacketLossRate
          peakPacketLossRate
          avgBandwidthIn
          avgBandwidthOut
          avgConnectionTime
          totalActiveSessions
        }
      }
    }
  }
  """

  static let GetClusterBootOps = """
  # Cluster-ops boot aggregate (operator view, token-attributed rows only)
  query GetClusterBootOps($clusterId: ID, $timeRange: TimeRangeInput) {
    analytics {
      infra {
        clusterBootOps(clusterId: $clusterId, timeRange: $timeRange) {
          servingClusterId
          nodeId
          protocol
          bootCount
          errorCount
          p95TtfMs
          cacheHitRatio
        }
      }
    }
  }
  """

  static let GetClusterInvites = """
  # Fetch invites for a cluster you own
  query GetClusterInvites($clusterId: ID!) {
    clusterInvites(clusterId: $clusterId) {
      id
      clusterId
      clusterName
      invitedTenantId
      invitedTenantName
      inviteToken
      accessLevel
      status
      createdAt
      expiresAt
    }
  }
  """

  static let GetClusterMediaConsent = """
  query GetClusterMediaConsent($clusterId: ID!) {
    clusterMediaConsent(clusterId: $clusterId) {
      __typename
      ... on MediaCapacityConsent {
        clusterId
        revision
        allowIngest
        allowServe
        allowExternalSource
        canManage
        rollout {
          ...MediaPlacementRolloutFields
        }
      }
      ... on MediaPlacementError {
        ...MediaPlacementErrorFields
      }
      ... on AuthError {
        message
      }
      ... on NotFoundError {
        message
      }
    }
  }
  """

  static let GetClusterMediaConsentChange = """
  query GetClusterMediaConsentChange($clusterId: ID!, $idempotencyKey: String!) {
    clusterMediaConsentChange(clusterId: $clusterId, idempotencyKey: $idempotencyKey) {
      __typename
      ... on MediaCapacityConsentChange {
        ...MediaCapacityConsentChangeFields
      }
      ... on MediaPlacementError {
        ...MediaPlacementErrorFields
      }
      ... on AuthError {
        message
      }
      ... on NotFoundError {
        message
      }
    }
  }
  """

  static let GetClusterQoeOps = """
  # Cluster-ops viewer-QoE aggregate (operator view, token-attributed rows only).
  query GetClusterQoeOps($clusterId: ID, $timeRange: TimeRangeInput) {
    analytics {
      infra {
        clusterQoeOps(clusterId: $clusterId, timeRange: $timeRange) {
          servingClusterId
          nodeId
          protocol
          sessionCount
          rebufferingRatio
          frameDropRatio
          avgBitrateBps
        }
      }
    }
  }
  """

  static let GetClusterTrafficMatrix = """
  # Cross-cluster routing traffic matrix from hourly rollups
  query GetClusterTrafficMatrix($timeRange: TimeRangeInput, $noCache: Boolean = false) {
    analytics {
      infra {
        clusterTrafficMatrix(timeRange: $timeRange, noCache: $noCache) {
          clusterId
          remoteClusterId
          eventCount
          successCount
          avgLatencyMs
          avgDistanceKm
          successRate
          maxLatencyMs
        }
      }
    }
  }
  """

  static let GetClusterWorkload = """
  # Owner-only infrastructure workload. Kept separate from generally available
  # traffic analytics so a non-owner authorization error cannot null that query.
  query GetClusterWorkload($clusterId: ID, $timeRange: TimeRangeInput, $noCache: Boolean = false) {
    analytics {
      infra {
        clusterWorkload(clusterId: $clusterId, timeRange: $timeRange, noCache: $noCache) {
          clusterId
          nodeId
          workKind
          measurementKind
          storageScope
          observedAt
          eventCount
          activeCount
          bytes
          mediaSeconds
          errorCount
        }
      }
    }
  }
  """

  static let GetClustersAccess = """
  # Fetch cluster access permissions and resource limits for the current tenant
  query GetClustersAccess {
    clustersAccess {
      clusterId
      clusterName
      accessLevel
      resourceLimits
      allowPrivatePullSources
    }
  }
  """

  static let GetClustersAvailable = """
  # Fetch list of clusters available for tenant enrollment with tier requirements
  query GetClustersAvailable {
    clustersAvailable {
      clusterId
      clusterName
      tiers
      autoEnroll
    }
  }
  """

  static let GetConnectionEvents = """
  # Fetch paginated viewer connection events with geographic and session details
  # Returns connect/disconnect events for analytics and monitoring
  query GetConnectionEvents(
    $streamId: ID
    $timeRange: TimeRangeInput
    $first: Int = 50
    $after: String
    $noCache: Boolean = false
  ) {
    analytics {
      lifecycle {
        connectionEventsConnection(
          streamId: $streamId
          timeRange: $timeRange
          noCache: $noCache
          page: { first: $first, after: $after }
        ) {
          edges {
            cursor
            node {
              eventId
              timestamp
              streamId
              stream {
                streamId
              }
              sessionId
              connectionAddr
              connector
              nodeId
              clusterId
              originClusterId
              controlCellId
              countryCode
              city
              latitude
              longitude
              clientBucket {
                h3Index
                resolution
              }
              nodeBucket {
                h3Index
                resolution
              }
              eventType
              sessionDurationSeconds
              bytesTransferred
            }
          }
          pageInfo {
            hasNextPage
            endCursor
          }
          totalCount
        }
      }
    }
  }
  """

  static let GetConversation = """
  query GetConversation($id: ID!) {
    conversation(id: $id) {
      id
      subject
      status
      unreadCount
      createdAt
      updatedAt
    }
  }
  """

  static let GetConversationsConnection = """
  query GetConversationsConnection($first: Int, $after: String) {
    conversationsConnection(page: { first: $first, after: $after }) {
      edges {
        cursor
        node {
          id
          subject
          status
          unreadCount
          createdAt
          updatedAt
          lastMessage {
            id
            content
            sender
            createdAt
          }
        }
      }
      pageInfo {
        hasNextPage
        hasPreviousPage
        startCursor
        endCursor
      }
      totalCount
    }
  }
  """

  static let GetFederationEvents = """
  # Federation events: origin pulls, peer connections, leader elections
  query GetFederationEvents($timeRange: TimeRangeInput!, $first: Int = 50, $eventType: String) {
    analytics {
      infra {
        federationEventsConnection(timeRange: $timeRange, first: $first, eventType: $eventType) {
          edges {
            cursor
            node {
              timestamp
              eventType
              localCluster
              remoteCluster
              streamName
              streamId
              sourceNode
              destNode
              dtscUrl
              latencyMs
              timeToLiveMs
              failureReason
              queriedClusters
              respondingClusters
              totalCandidates
              bestRemoteScore
              peerCluster
              role
              reason
              controlCellId
              originClusterId
            }
          }
          pageInfo {
            hasNextPage
            endCursor
          }
          totalCount
        }
      }
    }
  }
  """

  static let GetFederationSummary = """
  # Aggregated federation summary: event counts by type, latency, failure rate
  query GetFederationSummary($timeRange: TimeRangeInput!, $noCache: Boolean = false) {
    analytics {
      infra {
        federationSummary(timeRange: $timeRange, noCache: $noCache) {
          eventCounts {
            eventType
            count
            failureCount
            avgLatencyMs
          }
          totalEvents
          overallAvgLatencyMs
          overallFailureRate
        }
      }
    }
  }
  """

  static let GetGeographicDistribution = """
  # Fetch geographic viewer distribution with top countries and cities
  # Returns aggregated viewer counts and percentages for geographic analytics
  query GetGeographicDistribution($streamId: ID, $timeRange: TimeRangeInput, $topN: Int = 10) {
    analytics {
      usage {
        streaming {
          geographicDistribution(streamId: $streamId, timeRange: $timeRange, topN: $topN) {
            timeRange {
              start
              end
            }
            streamId
            topCountries {
              countryCode
              viewerCount
              percentage
            }
            topCities {
              city
              countryCode
              viewerCount
              percentage
              latitude
              longitude
            }
            uniqueCountries
            uniqueCities
            totalViewers
            viewersByCountry {
              timestamp
              countryCode
              viewerCount
            }
          }
        }
      }
    }
  }
  """

  static let GetIncident = """
  # One incident with its alerts and timeline
  query GetIncident($id: ID!) {
    incident(id: $id) {
      incident {
        ...IncidentFields
      }
      alerts {
        fingerprint
        status
        labels
        annotations
        startsAt
        endsAt
        generatorUrl
      }
      timeline {
        id
        kind
        actorUserId
        createdAt
        note
        assignedTo
        reportId
        channel
        resolution
        alertFingerprint
        alertname
      }
    }
  }
  """

  static let GetIncidents = """
  # Incidents on clusters the current tenant owns, newest first
  query GetIncidents($first: Int = 50, $after: String, $filter: IncidentFilterInput) {
    incidentsConnection(page: { first: $first, after: $after }, filter: $filter) {
      nodes {
        ...IncidentFields
      }
      pageInfo {
        hasNextPage
        endCursor
      }
      totalCount
    }
  }
  """

  static let GetInfrastructureMetrics = """
  # Fetch infrastructure node metrics (aggregated + hourly time-series)
  # Split from GetInfrastructureOverview to stay within query complexity limits
  query GetInfrastructureMetrics(
    $timeRange: TimeRangeInput
    $first: Int = 100
    $noCache: Boolean = false
  ) {
    analytics {
      infra {
        nodeMetricsAggregated(timeRange: $timeRange, noCache: $noCache) {
          nodeId
          clusterId
          avgCpu
          avgMemory
          avgDisk
          avgShm
          totalBandwidthIn
          totalBandwidthOut
          sampleCount
        }
        nodeMetrics1hConnection(timeRange: $timeRange, noCache: $noCache, page: { first: $first }) {
          edges {
            cursor
            node {
              timestamp
              nodeId
              avgCpu
              peakCpu
              avgMemory
              peakMemory
              avgDisk
              peakDisk
              avgShm
              peakShm
              totalBandwidthIn
              totalBandwidthOut
              wasHealthy
            }
          }
          pageInfo {
            ...PageInfoFields
          }
          totalCount
        }
      }
    }
  }
  """

  static let GetInfrastructureNode = """
  # Fetch a single infrastructure node by its global relay ID
  query GetInfrastructureNode($id: ID!) {
    node(id: $id) {
      ... on InfrastructureNode {
        id
        nodeId
        nodeName
        clusterId
        nodeType
        region
        externalIp
        latitude
        longitude
        cpuCores
        memoryGb
        diskGb
        lastHeartbeat
        tags
        capacity {
          ...NodeCapacityFields
        }
        effectiveMode
        routingImpactPreview {
          activeStreams
          activeViewers
        }
        liveState {
          cpuPercent
          ramUsedBytes
          ramTotalBytes
          isHealthy
          activeStreams
          updatedAt
          diskUsedBytes
          diskTotalBytes
          location
        }
      }
    }
  }
  """

  static let GetInfrastructureOverview = """
  # Fetch tenant info and clusters for infrastructure dashboard
  # Nodes: use GetNodesConnection. Metrics: use GetInfrastructureMetrics.
  query GetInfrastructureOverview {
    tenant {
      id
      name
      cluster
      createdAt
    }
    clustersConnection(page: { first: 25 }) {
      edges {
        cursor
        node {
          id
          clusterId
          clusterName
          clusterType
          deploymentModel
          maxConcurrentStreams
          maxConcurrentViewers
          capacity {
            ...ClusterCapacityFields
          }
          healthStatus
          createdAt
          visibility
        }
      }
      pageInfo {
        ...PageInfoFields
      }
      totalCount
    }
  }
  """

  static let GetInvoices = """
  # Fetch paginated list of invoices with line items and payment status
  query GetInvoices($first: Int = 50, $after: String) {
    invoicesConnection(page: { first: $first, after: $after }) {
      edges {
        cursor
        node {
          id
          amount
          meteredAmount
          grossMeteredAmount
          prepaidCreditApplied
          currency
          presentmentAmountCents
          presentmentCurrency
          presentmentUnitsPerEur
          presentmentReferenceDate
          finalizedAt
          status
          dueDate
          createdAt
          lineItems {
            lineKey
            meter
            unit
            dimensions
            description
            quantity
            includedQuantity
            billableQuantity
            unitPrice
            total
            currency
            clusterId
            clusterName
            clusterKind
            pricingSource
            pricingLabel
          }
        }
      }
      pageInfo {
        hasNextPage
        hasPreviousPage
        startCursor
        endCursor
      }
      totalCount
    }
  }
  """

  static let GetLivepeerNetwork = """
  # Public Livepeer network observations for the network explorer's Livepeer
  # view: orchestrator inventory with chain economics and measured history.
  query GetLivepeerNetwork(
    $region: String
    $start: Time
    $end: Time
    $includeInactive: Boolean
    $interval: LivepeerNetworkInterval
    $resource: String
    $ip: String
  ) {
    livepeerNetwork(
      region: $region
      start: $start
      end: $end
      includeInactive: $includeInactive
      interval: $interval
      resource: $resource
      ip: $ip
    ) {
      ...LivepeerNetworkFields
    }
  }
  """

  static let GetLivepeerNetworkDiagnostics = """
  # Platform-operator view of the Livepeer network: the public projection plus
  # each observation's observer and correlation record.
  query GetLivepeerNetworkDiagnostics(
    $region: String
    $start: Time
    $end: Time
    $includeInactive: Boolean
    $interval: LivepeerNetworkInterval
    $resource: String
    $ip: String
  ) {
    livepeerNetworkDiagnostics(
      region: $region
      start: $start
      end: $end
      includeInactive: $includeInactive
      interval: $interval
      resource: $resource
      ip: $ip
    ) {
      network {
        ...LivepeerNetworkFields
      }
      observations {
        observerId
        details
      }
    }
  }
  """

  static let GetMarketplaceClusters = """
  # Fetch available marketplace clusters with pricing, eligibility, and subscription status
  # Returns publicly available clusters users can browse and subscribe to
  query GetMarketplaceClusters($first: Int = 50, $after: String) {
    marketplaceClusters(first: $first, after: $after) {
      clusterId
      clusterName
      shortDescription
      visibility
      pricingModel
      monthlyPriceCents
      ownerName
      isSubscribed
      subscriptionStatus
      requiresApproval
      isEligible
      denialReason
      currentUtilization
      maxConcurrentStreams
      maxConcurrentViewers
    }
  }
  """

  static let GetMediaPlacementChange = """
  query GetMediaPlacementChange($scope: MediaPlacementScopeInput!, $idempotencyKey: String!) {
    mediaPlacementChange(scope: $scope, idempotencyKey: $idempotencyKey) {
      __typename
      ... on MediaPlacementChange {
        ...MediaPlacementChangeFields
      }
      ... on MediaPlacementError {
        ...MediaPlacementErrorFields
      }
      ... on AuthError {
        message
      }
      ... on NotFoundError {
        message
      }
    }
  }
  """

  static let GetMediaPlacementOptions = """
  query GetMediaPlacementOptions(
    $scope: MediaPlacementScopeInput!
    $filter: MediaPlacementOptionsFilter
    $after: String
    $first: Int
  ) {
    mediaPlacementOptions(scope: $scope, filter: $filter, after: $after, first: $first) {
      __typename
      ... on MediaPlacementOptionsConnection {
        nodes {
          id
          name
          kind
          clusterClass
          region
          ownerId
          clusterId
          eligible
          reason
        }
        pageInfo {
          hasNextPage
          endCursor
        }
      }
      ... on MediaPlacementError {
        ...MediaPlacementErrorFields
      }
      ... on AuthError {
        message
      }
      ... on NotFoundError {
        message
      }
    }
  }
  """

  static let GetMediaPlacementPolicy = """
  query GetMediaPlacementPolicy($scope: MediaPlacementScopeInput!) {
    mediaPlacementPolicy(scope: $scope) {
      __typename
      ... on MediaPlacementPolicyState {
        scope {
          kind
          streamId
        }
        revision
        parentRevision
        activeRevision
        activeParentRevision
        verbs {
          verb
          ownRules {
            ...MediaPlacementRulesFields
          }
          inheritedRules {
            ...MediaPlacementRulesFields
          }
          requestedEffective {
            schemaVersion
            digest
            layers {
              allow {
                any {
                  ...MediaPlacementSelectorFields
                }
              }
              deny {
                ...MediaPlacementSelectorFields
              }
            }
            groups {
              ...MediaPlacementGroupFields
            }
          }
        }
        rollout {
          ...MediaPlacementRolloutFields
        }
        actions {
          canRead
          canPreview
          canManage
          canInspectPrivateCandidates
        }
        features {
          schemaVersion
          geographicSpillover
          priceOrdering
          supportedPresets
        }
      }
      ... on MediaPlacementError {
        ...MediaPlacementErrorFields
      }
      ... on AuthError {
        message
      }
      ... on NotFoundError {
        message
      }
    }
  }
  """

  static let GetMessagesConnection = """
  query GetMessagesConnection($conversationId: ID!, $first: Int, $after: String) {
    messagesConnection(conversationId: $conversationId, page: { first: $first, after: $after }) {
      edges {
        cursor
        node {
          id
          conversationId
          content
          sender
          createdAt
        }
      }
      pageInfo {
        hasNextPage
        hasPreviousPage
        startCursor
        endCursor
      }
      totalCount
    }
  }
  """

  static let GetMollieMandates = """
  query GetMollieMandates {
    mollieMandates {
      mandateId
      customerId
      status
      method
      createdAt
    }
  }
  """

  static let GetMyClusterInvites = """
  # Fetch cluster invitations sent to the current tenant
  # Returns pending invites with access level and expiration details
  query GetMyClusterInvites {
    myClusterInvites {
      id
      clusterId
      clusterName
      invitedTenantId
      invitedTenantName
      inviteToken
      accessLevel
      status
      expiresAt
      createdAt
    }
  }
  """

  static let GetMySubscriptions = """
  # Fetch list of cluster subscriptions for the current tenant
  query GetMySubscriptions {
    mySubscriptions {
      id
      clusterId
      clusterName
      clusterType
      healthStatus
      createdAt
      isDefaultCluster
      isSubscribed
      isPlatformOfficial
      regionId
    }
  }
  """

  static let GetNetworkOverview = """
  # Combined network topology + federation traffic for the network dashboard page
  # Requires authentication (returns tenant-scoped cluster traffic)
  query GetNetworkOverview($timeRange: TimeRangeInput!) {
    networkStatus {
      clusters {
        clusterId
        name
        region
        latitude
        longitude
        nodeCount
        healthyNodeCount
        peerCount
        status
        clusterType
        shortDescription
        currentStreams
        currentViewers
        egressMbps
        egressCapacityMbps
        egressUsableMbps
        defaultBudgetNodes
        ingressMbps
      }
      peerConnections {
        sourceCluster
        targetCluster
        connected
      }
      nodes {
        nodeId
        name
        nodeType
        latitude
        longitude
        status
        clusterId
      }
      serviceInstances {
        instanceId
        serviceId
        clusterId
        nodeId
        status
        healthStatus
      }
      totalNodes
      healthyNodes
      updatedAt
    }
    analytics {
      infra {
        clusterTrafficMatrix(timeRange: $timeRange) {
          clusterId
          remoteClusterId
          eventCount
          successCount
          avgLatencyMs
          avgDistanceKm
          successRate
          localLatitude
          localLongitude
          remoteLatitude
          remoteLongitude
        }
        federationSummary(timeRange: $timeRange) {
          eventCounts {
            eventType
            count
            failureCount
            avgLatencyMs
          }
          totalEvents
          overallAvgLatencyMs
          overallFailureRate
        }
      }
    }
  }
  """

  static let GetNetworkStatus = """
  # Public network status for marketing/status maps. Anonymous callers receive
  # clusters explicitly published to public topology, including public node
  # placement. Authenticated tenants receive public topology plus subscribed or
  # owned clusters, with cluster-level load counters for every visible cluster;
  # service-instance inventory is included only for owned clusters.
  query GetNetworkStatus {
    networkStatus {
      clusters {
        clusterId
        name
        region
        latitude
        longitude
        nodeCount
        healthyNodeCount
        peerCount
        status
        clusterType
        shortDescription
        currentStreams
        currentViewers
        egressMbps
        egressCapacityMbps
        egressUsableMbps
        defaultBudgetNodes
        ingressMbps
        services
      }
      peerConnections {
        sourceCluster
        targetCluster
        connected
        connectionType
      }
      nodes {
        nodeId
        name
        nodeType
        latitude
        longitude
        status
        clusterId
      }
      serviceInstances {
        instanceId
        serviceId
        clusterId
        nodeId
        status
        healthStatus
      }
      totalNodes
      healthyNodes
      updatedAt
    }
  }
  """

  static let GetNetworkSummary = """
  # Public platform summary for the network explorer's counters and charts:
  # live load, window totals, series and viewer countries of the public-topology
  # clusters, aggregated across every account.
  query GetNetworkSummary($window: NetworkSummaryWindow) {
    networkSummary(window: $window) {
      generatedAt
      window {
        name
        start
        end
        interval
      }
      live {
        streams
        viewers
        ingressMbps
        egressMbps
        egressCapacityMbps
        nodesHealthy
        nodesTotal
        clusters
        livepeerOrchestratorsActive
        activeBroadcasters
      }
      totals {
        viewerHours
        uniqueViewers
        activeBroadcasters
        activeAccounts
        egressBytes
        streamHours
        peakViewers
        transcodeSeconds {
          livepeer
          local
        }
        transcodeSecondsByCodec {
          h264
          hevc
          av1
          vp9
        }
        storage {
          hotBytes
          coldBytes
        }
        artifacts {
          vod {
            count
            bytes
          }
          clip {
            count
            bytes
          }
          dvr {
            count
            bytes
          }
        }
      }
      regions {
        region
        clusterIds
        live {
          streams
          viewers
          ingressMbps
          egressMbps
        }
        totals {
          viewerHours
          egressBytes
          streamHours
          transcodeSeconds
        }
      }
      clusters {
        clusterId
        region
        live {
          streams
          viewers
          ingressMbps
          egressMbps
        }
        totals {
          viewerHours
          egressBytes
          streamHours
          transcodeSeconds
        }
      }
      series {
        ts
        viewerHours
        peakViewers
        egressBytes
        streamHours
        transcodeSecondsLivepeer
        transcodeSecondsLocal
        storageHotBytes
        storageColdBytes
        activeBroadcasters
      }
      countries {
        countryCode
        viewerHours
        egressBytes
      }
    }
  }
  """

  static let GetNodeCapacity = """
  query GetNodeCapacity($id: ID!) {
    node(id: $id) {
      ... on InfrastructureNode {
        nodeId
        capacity {
          ...NodeCapacityFields
        }
      }
    }
  }
  """

  static let GetNodeMetrics = """
  # Fetch paginated node metrics including CPU, memory, disk, network, and connection data
  # Used for individual node monitoring and resource tracking
  query GetNodeMetrics(
    $nodeId: String
    $timeRange: TimeRangeInput
    $first: Int = 100
    $after: String
    $noCache: Boolean = false
  ) {
    analytics {
      infra {
        nodeMetricsConnection(
          nodeId: $nodeId
          timeRange: $timeRange
          noCache: $noCache
          page: { first: $first, after: $after }
        ) {
          edges {
            cursor
            node {
              timestamp
              nodeId
              cpuUsage
              memoryTotal
              memoryUsed
              diskTotal
              diskUsed
              shmTotal
              shmUsed
              networkRx
              networkTx
              upSpeed
              downSpeed
              connectionsCurrent
              status
            }
          }
          pageInfo {
            hasNextPage
            endCursor
          }
          totalCount
        }
      }
    }
  }
  """

  static let GetNodePerformance5m = """
  # 5-minute node performance aggregates
  query GetNodePerformance5m(
    $nodeId: String
    $timeRange: TimeRangeInput
    $first: Int = 100
    $after: String
  ) {
    analytics {
      infra {
        nodePerformance5mConnection(
          nodeId: $nodeId
          timeRange: $timeRange
          page: { first: $first, after: $after }
        ) {
          edges {
            cursor
            node {
              id
              timestamp
              nodeId
              avgCpu
              maxCpu
              avgMemory
              maxMemory
              totalBandwidth
              avgStreams
              maxStreams
            }
          }
          pageInfo {
            ...PageInfoFields
          }
          totalCount
        }
      }
    }
  }
  """

  static let GetNodesConnection = """
  # Fetch paginated list of nodes with filtering by cluster, status, and type
  query GetNodesConnection(
    $clusterId: String
    $status: NodeStatus
    $type: String
    $first: Int = 25
    $after: String
  ) {
    nodesConnection(
      clusterId: $clusterId
      status: $status
      type: $type
      page: { first: $first, after: $after }
    ) {
      edges {
        cursor
        node {
          ...NodeListFields
        }
      }
      pageInfo {
        ...PageInfoFields
      }
      totalCount
    }
  }
  """

  static let GetOrchestrator = """
  # Side-panel data: identity + every known instance (with its own
  # price/capabilities/hardware) + every per-(gateway, instance) vantage row.
  # Multiple instances of the same orch may have legitimately different prices
  # even though they share the eth address.
  query GetOrchestrator($orchAddr: String!) {
    orchestrator(orchAddr: $orchAddr) {
      orchestrator {
        ...OrchestratorListFields
      }
      instances {
        ...OrchestratorInstanceFields
      }
      vantages {
        __typename
        tenantId
        gatewayId
        gatewayRegion
        orchAddr
        resolvedIp
        latitude
        longitude
        city
        countryCode
        geoSource
        geoResolvedAt
        latestLatencyMs
        score
        dialedRecently
        lastSeen
      }
    }
  }
  """

  static let GetOrchestratorInstances = """
  # Public per-instance rows. Each carries its own
  # price/capabilities/hardware — usually consistent across an orch's pool but
  # not guaranteed.
  query GetOrchestratorInstances($orchAddr: String) {
    orchestratorInstances(orchAddr: $orchAddr) {
      ...OrchestratorInstanceFields
    }
  }
  """

  static let GetOrchestratorPerformanceSeries = """
  # Time-series performance points for the side panel's mini-chart.
  # `meanLatencyMs` is server-pre-computed.
  query GetOrchestratorPerformanceSeries(
    $orchAddr: String!
    $timeRange: TimeRangeInput!
    $interval: String
    $gatewayId: String
    $resolvedIp: String
  ) {
    orchestratorPerformanceSeries(
      orchAddr: $orchAddr
      timeRange: $timeRange
      interval: $interval
      gatewayId: $gatewayId
      resolvedIp: $resolvedIp
    ) {
      timestamp
      gatewayId
      gatewayRegion
      resolvedIp
      attempts
      successes
      failures
      meanLatencyMs
      maxLatencyMs
      transcodeAttempts
      transcodeSuccesses
      transcodeFailures
      transcodeMeanOverallMs
      transcodeMaxOverallMs
      transcodePixels
      aiAttempts
      aiSuccesses
      aiFailures
      aiMeanLatencyMs
      aiMaxLatencyMs
    }
  }
  """

  static let GetOrchestratorVantages = """
  # Public per-vantage Livepeer observations for the federation map's pin toggle.
  # Filter by `orchAddr` from the side panel.
  query GetOrchestratorVantages($orchAddr: String) {
    orchestratorVantages(orchAddr: $orchAddr) {
      __typename
      tenantId
      gatewayId
      gatewayRegion
      orchAddr
      resolvedIp
      latitude
      longitude
      city
      countryCode
      geoSource
      geoResolvedAt
      latestLatencyMs
      score
      dialedRecently
      lastSeen
    }
  }
  """

  static let GetOrchestratorsConnection = """
  # Fetch the orchestrator list for the federation map. Vantage-independent
  # state only; the map merges this with `orchestratorVantages` to render
  # multi-IP / multi-region observation.
  query GetOrchestratorsConnection($orchAddr: String, $first: Int = 200, $after: String) {
    orchestratorsConnection(orchAddr: $orchAddr, page: { first: $first, after: $after }) {
      nodes {
        ...OrchestratorListFields
      }
      totalCount
    }
  }
  """

  static let GetPayments = """
  query GetPayments($page: ConnectionInput) {
    paymentsConnection(page: $page) {
      edges {
        cursor
        node {
          id
          invoiceId
          method
          amount
          currency
          status
          confirmedAt
          createdAt
          updatedAt
          conversion {
            originalAmountCents
            originalCurrency
            eurAmountCents
            unitsPerEur
            source
            referenceDate
          }
        }
      }
      pageInfo {
        hasNextPage
        endCursor
      }
      totalCount
    }
  }
  """

  static let GetPendingSubscriptions = """
  # Fetch pending subscription requests for a cluster you own
  query GetPendingSubscriptions($clusterId: ID!) {
    pendingSubscriptions(clusterId: $clusterId) {
      id
      tenantId
      tenantName
      clusterId
      clusterName
      subscriptionStatus
      requestedAt
      accessLevel
    }
  }
  """

  static let GetPlatformAutomaticTopup = """
  query GetPlatformAutomaticTopup($tenantId: ID!) {
    platformAutomaticTopup(tenantId: $tenantId) {
      enabled
      thresholdEurCents
      netAmountMinor
      monthlyGrossLimitMinor
      currency
      pausedReason
      monthlyReservedOrSpentMinor
      available
      unavailableReason
      consentVersion
    }
  }
  """

  static let GetPlatformClusters = """
  # Platform-operator cluster pivot: every cluster with live stats and
  # resident tenants. Requires the platform_operator grant.
  query GetPlatformClusters {
    platform {
      clusters {
        cluster {
          id
          clusterId
          clusterName
          clusterType
        }
        liveStats {
          clusterId
          activeStreams
          currentViewers
          uploadBytesPerSec
          downloadBytesPerSec
          activeNodes
          egressBudgetBytesPerSec
          egressUsableBytesPerSec
          egressObservedBytesPerSec
          defaultBudgetNodes
        }
        tenants {
          id
          name
          subdomain
        }
        tenantCount
      }
    }
  }
  """

  static let GetPlatformIncidents = """
  # Platform-operator incident list across platform and tenant scopes.
  # Requires the platform_operator grant.
  query GetPlatformIncidents($first: Int = 50, $after: String, $filter: PlatformIncidentFilterInput) {
    platform {
      incidents(page: { first: $first, after: $after }, filter: $filter) {
        nodes {
          ...IncidentFields
        }
        pageInfo {
          hasNextPage
          endCursor
        }
        totalCount
      }
    }
  }
  """

  static let GetPlatformOverview = """
  # Fetch platform-wide aggregate metrics and daily statistics for dashboard overview
  # Returns total streams, viewers, bandwidth, and time-series data
  query GetPlatformOverview($timeRange: TimeRangeInput, $days: Int = 7) {
    analytics {
      overview(timeRange: $timeRange) {
        totalStreams
        activeStreams
        totalViewers
        averageViewers
        peakBandwidth
        streamHours
        egressGb
        peakViewers
        totalUploadBytes
        totalDownloadBytes
        viewerHours
        deliveredMinutes
        uniqueViewers
        ingestHours
        peakConcurrentViewers
        totalViews
        timeRange {
          start
          end
        }
        dailyStats(days: $days) {
          id
          date
          egressGb
          viewerHours
          uniqueViewers
          totalSessions
          totalViews
        }
      }
    }
  }
  """

  static let GetPlatformTenantBilling = """
  # Platform-operator drill-down: one tenant's billing surface (snapshot,
  # invoices, prepaid balance, transactions, usage). Requires the platform_operator grant.
  query GetPlatformTenantBilling($id: ID!, $invoicesFirst: Int = 25, $timeRange: TimeRangeInput) {
    platform {
      tenant(id: $id) {
        tenantId
        billing {
          subscription {
            automaticPrepaidUsage
            id
            tierId
            billingModel
            entitlementOverrides {
              key
              value
            }
          }
          snapshot {
            billingModel
            status
            tierName
            nextBillingDate
            outstandingAmount
            overdueInvoices
            prepaidBalanceCents
            currency
            subscribedAt
          }
          lifecycle {
            billingStatus
            collectionReady
            collectionProvider
            effectiveBasePrice
            operatorGrant {
              basePrice
              waiveUsage
              collection
              expiresAt
              fallbackTierName
              fallbackTierDisplayName
            }
            freeFallback {
              reason
              at
              stage
              providerCancelled
            }
            pendingTier {
              displayName
            }
            pendingEffectiveAt
            pendingReason
            pendingTierState
          }
          invoices(page: { first: $invoicesFirst }) {
            edges {
              node {
                id
                amount
                currency
                presentmentAmountCents
                presentmentCurrency
                presentmentUnitsPerEur
                presentmentReferenceDate
                status
                dueDate
                createdAt
              }
            }
            totalCount
          }
          prepaidBalance {
            balanceCents
            currency
            paymentGrace {
              active
              endsAt
              remainingCreditCents
              mediaRecoveryUntil
            }
          }
          balanceTransactions(page: { first: 25 }, timeRange: $timeRange) {
            nodes {
              id
              amountCents
              balanceAfterCents
              transactionType
              description
              createdAt
            }
            totalCount
          }
          usageRecords(page: { first: 50 }, timeRange: $timeRange) {
            nodes {
              id
              usageType
              usageValue
              clusterId
              periodStart
              periodEnd
            }
            totalCount
          }
        }
      }
    }
  }
  """

  static let GetPlatformTenantContent = """
  # Platform-operator drill-down: one tenant's content/account footprint.
  # Requires the platform_operator grant.
  query GetPlatformTenantContent($id: ID!) {
    platform {
      tenant(id: $id) {
        tenantId
        content {
          artifactCount
          userCount
          liveStreams
          lastStreamAt
        }
      }
    }
  }
  """

  static let GetPlatformTenantOverview = """
  # Platform-operator drill-down: identity + activity + the tenant's own
  # analytics overview. Requires the platform_operator grant.
  query GetPlatformTenantOverview($id: ID!, $timeRange: TimeRangeInput) {
    platform {
      tenant(id: $id) {
        tenantId
        tenant {
          id
          name
          subdomain
          createdAt
          customDomain
        }
        activity(timeRange: $timeRange) {
          liveStreams
          currentViewers
          ingestHours
          viewerHours
          egressGb
          uniqueViewers
          totalSessions
          apiRequests
          apiErrors
          lastStreamAt
        }
        overview(timeRange: $timeRange) {
          totalStreams
          activeStreams
          totalViewers
          viewerHours
          ingestHours
          egressGb
          uniqueViewers
          peakConcurrentViewers
        }
      }
    }
  }
  """

  static let GetPlatformTenants = """
  # Platform-operator god view: ranked cross-tenant activity index with
  # identity and billing columns. Requires the platform_operator grant.
  query GetPlatformTenants($timeRange: TimeRangeInput, $limit: Int) {
    platform {
      tenants(timeRange: $timeRange, limit: $limit) {
        generatedAt
        rows {
          tenantId
          tenant {
            id
            name
            subdomain
            createdAt
          }
          activity {
            liveStreams
            currentViewers
            ingestHours
            viewerHours
            egressGb
            uniqueViewers
            totalSessions
            apiRequests
            apiErrors
            lastStreamAt
          }
          billing {
            billingModel
            status
            tierName
            trialEndsAt
            outstandingAmount
            overdueInvoices
            prepaidBalanceCents
            currency
          }
        }
      }
    }
  }
  """

  static let GetPlayerBootSummary = """
  # Player startup (boot) summary for the player-experience dashboard
  query GetPlayerBootSummary($streamId: ID, $artifactHash: String, $timeRange: TimeRangeInput) {
    analytics {
      health {
        playerBootSummary(streamId: $streamId, artifactHash: $artifactHash, timeRange: $timeRange) {
          bootCount
          errorCount
          p50TtfMs
          p95TtfMs
          p99TtfMs
          avgGatewayResolveMs
          avgMistHydrateMs
          avgPlayerSelectMs
          avgConnectMs
          avgPrebufferMs
          cacheHitRatio
        }
      }
    }
  }
  """

  static let GetPlayerBootTimeSeries = """
  # Player startup (boot) summary bucketed over time — drives the TTF percentile
  # trend chart on the player-experience page.
  query GetPlayerBootTimeSeries(
    $streamId: ID
    $artifactHash: String
    $timeRange: TimeRangeInput
    $interval: String
  ) {
    analytics {
      health {
        playerBootTimeSeries(
          streamId: $streamId
          artifactHash: $artifactHash
          timeRange: $timeRange
          interval: $interval
        ) {
          timestamp
          bootCount
          p50TtfMs
          p95TtfMs
          p99TtfMs
        }
      }
    }
  }
  """

  static let GetPrepaidBalance = """
  query GetPrepaidBalance {
    prepaidBalance {
      id
      tenantId
      balanceCents
      reservedBalanceCents
      availableBalanceCents
      currency
      lowBalanceThresholdCents
      isLowBalance
      drainRateCentsPerHour
      paymentGrace {
        active
        endsAt
        remainingCreditCents
        mediaRecoveryUntil
      }
      createdAt
      updatedAt
    }
  }
  """

  static let GetProcessingUsage = """
  # Fetch transcoding/processing usage records for analytics
  # Returns detailed records and daily summaries for billing display
  query GetProcessingUsage(
    $streamId: ID
    $processType: String
    $timeRange: TimeRangeInput
    $first: Int = 100
    $after: String
  ) {
    analytics {
      usage {
        processing {
          processingUsageConnection(
            streamId: $streamId
            processType: $processType
            timeRange: $timeRange
            page: { first: $first, after: $after }
          ) {
            edges {
              cursor
              node {
                id
                timestamp
                nodeId
                streamId
                stream {
                  streamId
                }
                processType
                trackType
                durationMs
                inputCodec
                outputCodec
                width
                height
                outputWidth
                outputHeight
                outputFpsMeasured
                outputBitrateBps
                rtfOut
                pipelineLagMs
              }
            }
            pageInfo {
              hasNextPage
              endCursor
            }
            totalCount
            summaries {
              date
              livepeerSeconds
              livepeerSegmentCount
              livepeerUniqueStreams
              livepeerH264Seconds
              livepeerVp9Seconds
              livepeerAv1Seconds
              livepeerHevcSeconds
              nativeAvSeconds
              nativeAvSegmentCount
              nativeAvUniqueStreams
              nativeAvH264Seconds
              nativeAvVp9Seconds
              nativeAvAv1Seconds
              nativeAvHevcSeconds
              nativeAvAacSeconds
              nativeAvOpusSeconds
              audioSeconds
              videoSeconds
            }
          }
        }
      }
    }
  }
  """

  static let GetPushTargets = """
  # Fetch push targets for a stream (multistream/restreaming destinations)
  query GetPushTargets($streamId: ID!) {
    stream(id: $streamId) {
      id
      pushTargets {
        ...PushTargetFields
      }
    }
  }
  """

  static let GetRebufferingEventsConnection = """
  query GetRebufferingEventsConnection(
    $streamId: ID
    $nodeId: String
    $timeRange: TimeRangeInput
    $first: Int = 100
    $after: String
    $last: Int
    $before: String
    $noCache: Boolean = false
  ) {
    analytics {
      health {
        rebufferingEventsConnection(
          streamId: $streamId
          nodeId: $nodeId
          timeRange: $timeRange
          noCache: $noCache
          page: { first: $first, after: $after, last: $last, before: $before }
        ) {
          edges {
            cursor
            node {
              timestamp
              streamId
              nodeId
              bufferState
              previousState
              rebufferStart
              rebufferEnd
            }
          }
          pageInfo {
            hasNextPage
            hasPreviousPage
            startCursor
            endCursor
          }
          totalCount
        }
      }
    }
  }
  """

  static let GetRecordingChapters = """
  query GetRecordingChapters($id: ID!, $first: Int = 25, $after: String) {
    dvrRecording(id: $id) {
      id
      dvrHash
      status
      startedAt
      endedAt
      playbackId
      playbackPolicy {
        ...PlaybackPolicyFields
      }
      chapters(page: { first: $first, after: $after }) {
        nodes {
          chapterId
          startMs
          endMs
          state
          playbackId
          isCurrent
          hasGaps
        }
        pageInfo {
          hasNextPage
          endCursor
        }
        totalCount
      }
    }
  }
  """

  static let GetRecordingPlaybackPolicy = """
  # The playback policy of a recording, which its chapters follow.
  query GetRecordingPlaybackPolicy($id: ID!) {
    dvrRecording(id: $id) {
      id
      dvrHash
      title
      playbackPolicy {
        ...PlaybackPolicyFields
      }
    }
  }
  """

  static let GetRoutingEfficiency = """
  # Pre-aggregated routing efficiency summary (replaces client-side aggregation of raw events)
  query GetRoutingEfficiency($streamId: ID, $timeRange: TimeRangeInput) {
    analytics {
      infra {
        routingEfficiency(streamId: $streamId, timeRange: $timeRange) {
          totalDecisions
          successCount
          successRate
          avgRoutingDistance
          avgLatencyMs
          topCountries {
            countryCode
            requestCount
          }
        }
      }
    }
  }
  """

  static let GetRoutingEvents = """
  # Fetch paginated routing events for a specific stream
  # Trimmed field set for dashboard use; use full query for map/detail views
  query GetRoutingEvents(
    $streamId: ID
    $timeRange: TimeRangeInput
    $first: Int = 30
    $after: String
    $noCache: Boolean = false
  ) {
    analytics {
      infra {
        routingEventsConnection(
          streamId: $streamId
          timeRange: $timeRange
          noCache: $noCache
          page: { first: $first, after: $after }
        ) {
          edges {
            cursor
            node {
              timestamp
              streamId
              selectedNode
              nodeId
              status
              clientCountry
              clientLatitude
              clientLongitude
              nodeLatitude
              nodeLongitude
              nodeName
              clusterId
              selectedClusterId
              originClusterId
              controlCellId
              routingDistance
              candidatesCount
            }
          }
          pageInfo {
            hasNextPage
            endCursor
          }
          totalCount
        }
      }
    }
  }
  """

  static let GetRoutingEventsDetailed = """
  # Full routing events query with all fields for map/bucket visualization
  # Used by analytics/audience page; health page uses the trimmed GetRoutingEvents
  query GetRoutingEventsDetailed(
    $streamId: ID
    $timeRange: TimeRangeInput
    $first: Int = 50
    $after: String
    $noCache: Boolean = false
  ) {
    analytics {
      infra {
        routingEventsConnection(
          streamId: $streamId
          timeRange: $timeRange
          noCache: $noCache
          page: { first: $first, after: $after }
        ) {
          edges {
            cursor
            node {
              timestamp
              streamId
              selectedNode
              nodeId
              status
              details
              score
              clientCountry
              clientLatitude
              clientLongitude
              clientBucket {
                h3Index
                resolution
              }
              nodeLatitude
              nodeLongitude
              nodeName
              nodeBucket {
                h3Index
                resolution
              }
              routingDistance
              latencyMs
              candidatesCount
              eventType
              source
              streamTenantId
              clusterId
              remoteClusterId
              selectedClusterId
              originClusterId
              controlCellId
            }
          }
          pageInfo {
            hasNextPage
            endCursor
          }
          totalCount
        }
      }
    }
  }
  """

  static let GetSecurityActivity = """
  query GetSecurityActivity($first: Int, $after: String) {
    securityActivityConnection(first: $first, after: $after) {
      nodes {
        ...SecurityActivityFields
      }
      totalCount
      pageInfo {
        endCursor
        hasNextPage
      }
    }
  }
  """

  static let GetServerInfo = """
  # Fetch the platform release and shipped feature slugs; readable without a token
  query GetServerInfo {
    serverInfo {
      version
      features
    }
  }
  """

  static let GetServiceInstancesConnection = """
  # Fetch paginated service instances with filtering by cluster, node, and status
  # Returns running service instances with health and process details
  query GetServiceInstancesConnection(
    $clusterId: String
    $nodeId: String
    $status: InstanceStatus
    $first: Int = 50
    $after: String
  ) {
    analytics {
      infra {
        serviceInstancesConnection(
          clusterId: $clusterId
          nodeId: $nodeId
          status: $status
          page: { first: $first, after: $after }
        ) {
          edges {
            cursor
            node {
              id
              instanceId
              clusterId
              nodeId
              serviceId
              version
              port
              processId
              containerId
              status
              healthStatus
              startedAt
              stoppedAt
              lastHealthCheck
            }
          }
          pageInfo {
            hasNextPage
            hasPreviousPage
            startCursor
            endCursor
          }
          totalCount
        }
      }
    }
  }
  """

  static let GetServiceInstancesHealth = """
  # Get health status of service instances
  query GetServiceInstancesHealth($serviceId: String) {
    analytics {
      infra {
        serviceInstancesHealth(serviceId: $serviceId) {
          instanceId
          serviceId
          clusterId
          protocol
          host
          port
          healthEndpoint
          status
          lastHealthCheck
        }
      }
    }
  }
  """

  static let GetSessionQoeSummary = """
  # Viewer-experienced QoE summary (rebuffering, frame drops, bitrate, EBVS) for the
  # QoE dashboard. Read-time ratios over the player-reported session beacons.
  query GetSessionQoeSummary($streamId: ID, $artifactHash: String, $timeRange: TimeRangeInput) {
    analytics {
      health {
        sessionQoeSummary(streamId: $streamId, artifactHash: $artifactHash, timeRange: $timeRange) {
          sessionCount
          playedHours
          rebufferingRatio
          rebuffersPerHour
          avgRebufferMs
          frameDropRatio
          playbackFailureRate
          ebvsRate
          avgBitrateBps
          abrSwitchesPerHour
          avgLiveEdgeLatencyMs
        }
      }
    }
  }
  """

  static let GetSessionQoeTimeSeries = """
  # Viewer-experienced QoE bucketed over time — drives the rebuffering/bitrate trend
  # chart on the player-experience page.
  query GetSessionQoeTimeSeries(
    $streamId: ID
    $artifactHash: String
    $timeRange: TimeRangeInput
    $interval: String
  ) {
    analytics {
      health {
        sessionQoeTimeSeries(
          streamId: $streamId
          artifactHash: $artifactHash
          timeRange: $timeRange
          interval: $interval
        ) {
          timestamp
          sessionCount
          playedHours
          rebufferingRatio
          frameDropRatio
          avgBitrateBps
        }
      }
    }
  }
  """

  static let GetSigningKeysConnection = """
  # List the tenant's playback signing keys with optional status filter
  query GetSigningKeysConnection($status: String, $first: Int = 50, $after: String) {
    signingKeysConnection(status: $status, page: { first: $first, after: $after }) {
      edges {
        cursor
        node {
          ...SigningKeyFields
        }
      }
      pageInfo {
        hasNextPage
        hasPreviousPage
        startCursor
        endCursor
      }
      totalCount
    }
  }
  """

  static let GetSkipperConversation = """
  query GetSkipperConversation($id: ID!) {
    skipperConversation(id: $id) {
      id
      title
      messages {
        id
        role
        content
        confidence
        sources
        toolsUsed
        confidenceBlocks
        createdAt
      }
      createdAt
      updatedAt
    }
  }
  """

  static let GetSkipperConversations = """
  query GetSkipperConversations($limit: Int, $offset: Int) {
    skipperConversations(limit: $limit, offset: $offset) {
      id
      title
      createdAt
      updatedAt
    }
  }
  """

  static let GetSkipperReport = """
  query GetSkipperReport($id: ID!) {
    skipperReport(id: $id) {
      id
      trigger
      summary
      metricsReviewed
      rootCause
      recommendations {
        text
        confidence
      }
      createdAt
      readAt
    }
  }
  """

  static let GetSkipperReports = """
  query GetSkipperReports($limit: Int = 20, $offset: Int = 0) {
    skipperReports(limit: $limit, offset: $offset) {
      nodes {
        id
        trigger
        summary
        metricsReviewed
        rootCause
        recommendations {
          text
          confidence
        }
        createdAt
        readAt
      }
      totalCount
      unreadCount
    }
  }
  """

  static let GetSkipperUnreadReportCount = """
  query GetSkipperUnreadReportCount {
    skipperUnreadReportCount
  }
  """

  static let GetStorageArtifactsConnection = """
  query GetStorageArtifactsConnection($input: StorageArtifactsInput) {
    storageArtifactsConnection(input: $input) {
      nodes {
        key
        originType
        parentRecordingId
        kind
        id
        hash
        playbackId
        streamId
        streamTitle
        title
        secondaryLabel
        description
        errorMessage
        processingWaitReason
        originalFile {
          sizeBytes
        }
        sizeBytes
        status
        storageLocation
        storageClusterId
        syncStatus
        isSynced
        isFinalized
        hasLocalCopy
        createdAt
        updatedAt
        expiresAt
        effectiveRetention {
          retentionDays
          retentionUntil
          source
        }
        storageCost {
          perDay
          perMonth
          currency
        }
        deleteId
        retentionId
        thumbnailUrl
        durationSeconds
        tracks {
          type
          codec
          width
          height
          fps
          resolution
          bitrateKbps
          channels
          sampleRate
        }
        thumbnailAssets {
          posterUrl
          spriteVttUrl
          spriteJpgUrl
          assetKey
        }
      }
      totalCount
      hasNextPage
      limit
      offset
      lifecycleAvailable
      kindCounts {
        total
        vod
        dvr
        chapter
        clip
      }
    }
  }
  """

  static let GetStorageEventsConnection = """
  # Fetch storage lifecycle events (freeze + read-through cache fills)
  query GetStorageEventsConnection(
    $streamId: ID
    $assetType: String
    $timeRange: TimeRangeInput
    $first: Int = 50
    $after: String
  ) {
    analytics {
      lifecycle {
        storageEventsConnection(
          streamId: $streamId
          assetType: $assetType
          timeRange: $timeRange
          page: { first: $first, after: $after }
        ) {
          edges {
            cursor
            node {
              id
              timestamp
              assetHash
              action
              assetType
              sizeBytes
              nodeId
            }
          }
          pageInfo {
            hasNextPage
            endCursor
          }
          totalCount
        }
      }
    }
  }
  """

  static let GetStorageUsage = """
  # Fetch paginated storage usage metrics broken down by content type (DVR, clips, VOD)
  # Returns time-series storage data including frozen/archived content
  query GetStorageUsage(
    $nodeId: String
    $storageScope: String
    $timeRange: TimeRangeInput
    $first: Int = 100
    $after: String
  ) {
    analytics {
      usage {
        storage {
          storageUsageConnection(
            nodeId: $nodeId
            storageScope: $storageScope
            timeRange: $timeRange
            page: { first: $first, after: $after }
          ) {
            edges {
              cursor
              node {
                id
                timestamp
                nodeId
                storageScope
                dvrBytes
                clipBytes
                vodBytes
                totalBytes
                fileCount
                frozenDvrBytes
                frozenClipBytes
                frozenVodBytes
              }
            }
            pageInfo {
              hasNextPage
              hasPreviousPage
              startCursor
              endCursor
            }
            totalCount
          }
        }
      }
    }
  }
  """

  static let GetStream = """
  # Fetch stream with core fields, operational metrics, analytics, and current health
  query GetStream($id: ID!, $streamId: ID!, $timeRange: TimeRangeInput) {
    stream(id: $id) {
      ...StreamCoreFields
      recentPullSourceEvents(limit: 10) {
        id
        internalName
        eventKind
        detail
        createdAt
      }
      playbackPolicy {
        ...PlaybackPolicyFields
      }
      metrics {
        ...StreamMetricsFields
      }
    }
    analytics {
      health {
        streamHealthConnection(streamId: $streamId, timeRange: $timeRange, page: { first: 1 }) {
          edges {
            node {
              ...StreamHealthFields
            }
          }
        }
      }
    }
  }
  """

  static let GetStreamAnalyticsDailyConnection = """
  query GetStreamAnalyticsDailyConnection(
    $streamId: ID
    $timeRange: TimeRangeInput
    $first: Int = 100
    $after: String
    $last: Int
    $before: String
    $noCache: Boolean = false
  ) {
    analytics {
      usage {
        streaming {
          streamAnalyticsDailyConnection(
            streamId: $streamId
            timeRange: $timeRange
            noCache: $noCache
            page: { first: $first, after: $after, last: $last, before: $before }
          ) {
            edges {
              cursor
              node {
                id
                day
                streamId
                stream {
                  streamId
                }
                totalViews
                uniqueViewers
                uniqueCountries
                uniqueCities
                egressBytes
              }
            }
            pageInfo {
              hasNextPage
              hasPreviousPage
              startCursor
              endCursor
            }
            totalCount
          }
        }
      }
    }
  }
  """

  static let GetStreamAnalyticsSummariesConnection = """
  query GetStreamAnalyticsSummariesConnection(
    $timeRange: TimeRangeInput!
    $sortBy: StreamSummarySortField = EGRESS_GB
    $sortOrder: SortOrder = DESC
    $first: Int = 10
    $after: String
    $last: Int
    $before: String
  ) {
    analytics {
      usage {
        streaming {
          streamAnalyticsSummariesConnection(
            timeRange: $timeRange
            sortBy: $sortBy
            sortOrder: $sortOrder
            page: { first: $first, after: $after, last: $last, before: $before }
          ) {
            edges {
              cursor
              node {
                streamId
                stream {
                  streamId
                  name
                  metrics {
                    status
                  }
                }
                rangeEgressGb
                rangeUniqueViewers
                rangeTotalViews
                rangeViewerHours
                rangeEgressSharePercent
                rangeViewerSharePercent
              }
            }
            pageInfo {
              hasNextPage
              hasPreviousPage
              startCursor
              endCursor
            }
            totalCount
          }
        }
      }
    }
  }
  """

  static let GetStreamAnalyticsSummary = """
  # Stream analytics: summary stats, hourly viewer hours, daily analytics, and quality tiers
  # Loaded immediately on the analytics page
  query GetStreamAnalyticsSummary(
    $id: ID!
    $streamId: ID!
    $timeRange: TimeRangeInput
    $hourlyFirst: Int = 72
    $qualityFirst: Int = 30
  ) {
    stream(id: $id) {
      id
      streamId
      name
      playbackId
    }
    analytics {
      usage {
        streaming {
          streamAnalyticsSummary(streamId: $streamId, timeRange: $timeRange) {
            streamId
            rangeAvgViewers
            rangePeakConcurrentViewers
            rangeTotalViews
            rangeTotalSessions
            rangeAvgBufferHealth
            rangeAvgBitrate
            rangeAvgFps
            rangePacketLossRate
            rangeAvgConnectionTime
            rangeViewerHours
            rangeEgressGb
            rangeAvgSessionSeconds
            rangeAvgBytesPerSession
            rangeUniqueViewers
            rangeUniqueCountries
            rangeRebufferCount
            rangeIssueCount
            rangeBufferDryCount
            rangeQuality {
              tier2160pMinutes
              tier1440pMinutes
              tier1080pMinutes
              tier720pMinutes
              tier480pMinutes
              tierSdMinutes
              codecH264Minutes
              codecH265Minutes
              codecVp9Minutes
              codecAv1Minutes
            }
          }
          viewerHoursHourlyConnection(
            streamId: $streamId
            timeRange: $timeRange
            page: { first: $hourlyFirst }
          ) {
            edges {
              node {
                hour
                streamId
                uniqueViewers
                totalSessionSeconds
                viewerHours
                egressGb
              }
            }
          }
          streamAnalyticsDailyConnection(
            streamId: $streamId
            timeRange: $timeRange
            page: { first: 30 }
          ) {
            edges {
              node {
                day
                streamId
                totalViews
                uniqueViewers
                uniqueCountries
                uniqueCities
                egressBytes
              }
            }
          }
          qualityTierDailyConnection(
            streamId: $streamId
            timeRange: $timeRange
            page: { first: $qualityFirst }
          ) {
            edges {
              node {
                day
                streamId
                tier2160pMinutes
                tier1440pMinutes
                tier1080pMinutes
                tier720pMinutes
                tier480pMinutes
                tierSdMinutes
                codecH264Minutes
                codecH265Minutes
                codecVp9Minutes
                codecAv1Minutes
                avgBitrate
                avgFps
              }
            }
          }
        }
      }
    }
  }
  """

  static let GetStreamClips = """
  query GetStreamClips($id: ID!, $first: Int = 25, $after: String) {
    stream(id: $id) {
      clips(page: { first: $first, after: $after }) {
        nodes {
          key
          kind
          id
          hash
          playbackId
          streamId
          title
          secondaryLabel
          status
          createdAt
          updatedAt
          expiresAt
          sizeBytes
          durationSeconds
          storageLocation
          isSynced
          originType
          parentRecordingId
        }
        pageInfo {
          hasNextPage
          endCursor
        }
        totalCount
      }
    }
  }
  """

  static let GetStreamEvents = """
  # Fetch stream lifecycle events (historical)
  query GetStreamEvents($streamId: ID!, $timeRange: TimeRangeInput, $first: Int = 50) {
    analytics {
      lifecycle {
        streamEventsConnection(streamId: $streamId, timeRange: $timeRange, page: { first: $first }) {
          edges {
            cursor
            node {
              eventId
              type
              streamId
              nodeId
              status
              timestamp
              details
              payload
              source
            }
          }
          pageInfo {
            ...PageInfoFields
          }
          totalCount
        }
      }
    }
  }
  """

  static let GetStreamHealth5mTimeSeries = """
  # Stream health 5-minute aggregates time-series
  # Deferred load on the analytics page
  query GetStreamHealth5mTimeSeries($streamId: ID!, $timeRange: TimeRangeInput, $first: Int = 100) {
    analytics {
      health {
        streamHealth5mConnection(
          streamId: $streamId
          timeRange: $timeRange
          page: { first: $first }
        ) {
          edges {
            node {
              timestamp
              nodeId
              avgBitrate
              avgFps
              qualityTier
              issueCount
              rebufferCount
            }
          }
        }
      }
    }
  }
  """

  static let GetStreamHealthClients = """
  # Client-side health: rebuffering events and QoE metrics
  # Deferred load on the health page
  query GetStreamHealthClients($streamId: ID!, $timeRange: TimeRangeInput, $first: Int = 50) {
    analytics {
      health {
        rebufferingEventsConnection(
          streamId: $streamId
          timeRange: $timeRange
          page: { first: $first }
        ) {
          edges {
            node {
              timestamp
              streamId
              nodeId
              bufferState
              previousState
              rebufferStart
              rebufferEnd
            }
          }
        }
        clientQoeConnection(streamId: $streamId, timeRange: $timeRange, page: { first: $first }) {
          edges {
            node {
              timestamp
              streamId
              nodeId
              packetLossRate
              activeSessions
              avgBandwidthIn
              avgBandwidthOut
              avgConnectionTime
            }
          }
          pageInfo {
            hasNextPage
            endCursor
          }
        }
      }
    }
  }
  """

  static let GetStreamHealthCore = """
  # Primary stream health: raw metrics time-series and 5-minute aggregates
  # Loaded immediately on the health page
  query GetStreamHealthCore(
    $id: ID!
    $streamId: ID!
    $timeRange: TimeRangeInput
    $metricsFirst: Int = 50
  ) {
    stream(id: $id) {
      id
      name
      playbackId
      metrics {
        status
        isLive
        currentViewers
        bufferState
        qualityTier
        primaryWidth
        primaryHeight
        primaryFps
        primaryCodec
        primaryBitrate
        hasIssues
        issuesDescription
      }
    }
    analytics {
      health {
        streamHealthConnection(
          streamId: $streamId
          timeRange: $timeRange
          page: { first: $metricsFirst }
        ) {
          edges {
            node {
              timestamp
              streamId
              nodeId
              hasIssues
              issuesDescription
              bitrate
              fps
              width
              height
              codec
              qualityTier
              gopSize
              bufferState
              bufferHealth
              bufferSize
            }
          }
          pageInfo {
            hasNextPage
            endCursor
          }
        }
        streamHealth5mConnection(
          streamId: $streamId
          timeRange: $timeRange
          page: { first: $metricsFirst }
        ) {
          edges {
            cursor
            node {
              id
              timestamp
              nodeId
              rebufferCount
              issueCount
              sampleIssues
              avgBitrate
              avgFps
              bufferDryCount
              qualityTier
            }
          }
          pageInfo {
            hasNextPage
            endCursor
          }
          totalCount
        }
      }
    }
  }
  """

  static let GetStreamHealthLifecycle = """
  # Lifecycle health: track list snapshots and buffer events
  # Deferred/on-demand load on the health page
  query GetStreamHealthLifecycle(
    $streamId: ID!
    $timeRange: TimeRangeInput
    $bufferFirst: Int = 100
  ) {
    analytics {
      lifecycle {
        trackListConnection(streamId: $streamId, timeRange: $timeRange, page: { first: 20 }) {
          edges {
            node {
              timestamp
              streamId
              nodeId
              trackList
              trackCount
              tracks {
                trackName
                trackType
                codec
                bitrateKbps
                width
                height
                fps
                buffer
                jitter
                channels
                sampleRate
                hasBFrames
              }
            }
          }
          pageInfo {
            hasNextPage
            endCursor
          }
        }
        bufferEventsConnection(
          streamId: $streamId
          timeRange: $timeRange
          page: { first: $bufferFirst }
        ) {
          edges {
            cursor
            node {
              eventId
              timestamp
              nodeId
              bufferState
              eventData
              payload
            }
          }
          pageInfo {
            hasNextPage
            endCursor
          }
          totalCount
        }
      }
    }
  }
  """

  static let GetStreamHealthSummary = """
  # Pre-aggregated stream health summary for dashboard views
  query GetStreamHealthSummary($streamId: ID, $timeRange: TimeRangeInput) {
    analytics {
      health {
        streamHealthSummary(streamId: $streamId, timeRange: $timeRange) {
          avgBitrate
          avgFps
          avgBufferHealth
          totalRebufferCount
          totalIssueCount
          sampleCount
          hasActiveIssues
          currentQualityTier
        }
      }
    }
  }
  """

  static let GetStreamIngest = """
  query GetStreamIngest($id: ID!) {
    stream(id: $id) {
      id
      streamId
      name
      ingest {
        state
        isLive
        sessionId
        connectedAt
        liveSince
        endedAt
        resumableUntil
      }
    }
  }
  """

  static let GetStreamOverviewCharts = """
  # Stream overview charts: latest health snapshot for the sidebar/overview tile.
  # Deferred load on the stream detail page.
  # The overview page does NOT consume hourly connection / quality tier daily here
  # (those live on the analytics page via GetStreamAnalyticsSummary).
  query GetStreamOverviewCharts($streamId: ID!, $timeRange: TimeRangeInput, $healthFirst: Int = 24) {
    analytics {
      health {
        streamHealthConnection(
          streamId: $streamId
          timeRange: $timeRange
          page: { first: $healthFirst }
        ) {
          edges {
            node {
              timestamp
              hasIssues
              issuesDescription
              bitrate
              fps
              qualityTier
              bufferState
              bufferHealth
            }
          }
        }
      }
    }
  }
  """

  static let GetStreamOverviewCore = """
  # Stream overview: core fields, metrics, analytics summary, and viewer time-series
  # Loaded immediately on the stream detail page
  query GetStreamOverviewCore(
    $id: ID!
    $streamId: ID!
    $timeRange: TimeRangeInput
    $viewerFirst: Int = 100
    $viewerInterval: String = "1h"
  ) {
    stream(id: $id) {
      ...StreamCoreFields
  
      metrics {
        ...StreamMetricsFields
      }
    }
    analytics {
      usage {
        streaming {
          streamAnalyticsSummary(streamId: $streamId, timeRange: $timeRange) {
            streamId
            rangeAvgViewers
            rangePeakConcurrentViewers
            rangeTotalViews
            rangeTotalSessions
            rangeUniqueViewers
            rangeUniqueCountries
            rangeViewerHours
            rangeEgressGb
            rangeAvgSessionSeconds
            rangeAvgBytesPerSession
            rangeAvgBufferHealth
            rangeAvgBitrate
            rangeAvgFps
            rangePacketLossRate
            rangeAvgConnectionTime
            rangeRebufferCount
            rangeIssueCount
            rangeBufferDryCount
            rangeQuality {
              tier2160pMinutes
              tier1440pMinutes
              tier1080pMinutes
              tier720pMinutes
              tier480pMinutes
              tierSdMinutes
              codecH264Minutes
              codecH265Minutes
              codecVp9Minutes
              codecAv1Minutes
            }
          }
          viewerTimeSeriesConnection(
            streamId: $streamId
            timeRange: $timeRange
            interval: $viewerInterval
            page: { first: $viewerFirst }
          ) {
            edges {
              cursor
              node {
                timestamp
                streamId
                viewerCount
              }
            }
            pageInfo {
              ...PageInfoFields
            }
            totalCount
          }
        }
      }
    }
  }
  """

  static let GetStreamPlacementContext = """
  query GetStreamPlacementContext($id: ID!) {
    stream(id: $id) {
      id
      streamId
      ingestMode
      pullSource {
        enabled
        class
      }
      managedSource {
        sourceKind
        alwaysOn
        placementCount
      }
      sourceLocation {
        mode
        clusters {
          clusterId
          nodeIds
        }
        avoidNodeIds
      }
    }
  }
  """

  static let GetStreamRecordingEvents = """
  query GetStreamRecordingEvents($streamId: ID!) {
    analytics {
      lifecycle {
        recordingEventsConnection(streamId: $streamId, page: { first: 20 }, noCache: true) {
          edges {
            node {
              eventId
              type
              timestamp
              details
            }
          }
        }
      }
    }
  }
  """

  static let GetStreamRecordings = """
  query GetStreamRecordings($id: ID!, $first: Int = 25, $after: String) {
    stream(id: $id) {
      recordings(page: { first: $first, after: $after }) {
        nodes {
          key
          kind
          id
          hash
          playbackId
          streamId
          title
          secondaryLabel
          status
          createdAt
          updatedAt
          expiresAt
          sizeBytes
          durationSeconds
          storageLocation
          isSynced
          originType
          parentRecordingId
        }
        pageInfo {
          hasNextPage
          endCursor
        }
        totalCount
      }
    }
  }
  """

  static let GetStreamSessions = """
  # Fetch paginated viewer sessions for a stream.
  # Use GetStreamAnalyticsSummary and GetClientQoeSummary for aggregate counters.
  query GetStreamSessions(
    $streamId: ID
    $timeRange: TimeRangeInput
    $first: Int = 25
    $after: String
  ) {
    analytics {
      lifecycle {
        viewerSessionsConnection(
          streamId: $streamId
          timeRange: $timeRange
          page: { first: $first, after: $after }
        ) {
          edges {
            cursor
            node {
              id
              timestamp
              sessionId
              connector
              countryCode
              city
              durationSeconds
              connectionQuality
            }
          }
          pageInfo {
            ...PageInfoFields
          }
          totalCount
        }
      }
    }
  }
  """

  static let GetStreamingConfig = """
  query GetStreamingConfig {
    streamingConfig {
      preferredClusterLabel
      ingestDomain
      edgeDomain
      playDomain
      officialClusterLabel
      officialIngestDomain
      officialEdgeDomain
      officialPlayDomain
      globalIngestDomain
      globalEdgeDomain
      globalPlayDomain
      globalLivepeerDomain
      tenantIngestDomain
      tenantEdgeDomain
      tenantPlayDomain
      tenantLivepeerDomain
      srtPort
      rtmpPort
    }
  }
  """

  static let GetStreamsConnection = """
  # Fetch paginated list of streams with core fields and live status metrics
  query GetStreamsConnection($first: Int = 50, $after: String, $search: String) {
    streamsConnection(page: { first: $first, after: $after }, search: $search) {
      edges {
        cursor
        node {
          ...StreamCoreFields
          metrics {
            ...StreamMetricsListFields
          }
        }
      }
      pageInfo {
        ...PageInfoFields
      }
      totalCount
    }
  }
  """

  static let GetTenantAnalyticsDailyConnection = """
  query GetTenantAnalyticsDailyConnection(
    $timeRange: TimeRangeInput
    $first: Int = 100
    $after: String
    $last: Int
    $before: String
    $noCache: Boolean = false
  ) {
    analytics {
      usage {
        streaming {
          tenantAnalyticsDailyConnection(
            timeRange: $timeRange
            noCache: $noCache
            page: { first: $first, after: $after, last: $last, before: $before }
          ) {
            edges {
              cursor
              node {
                id
                day
                totalStreams
                totalViews
                uniqueViewers
                egressBytes
              }
            }
            pageInfo {
              hasNextPage
              hasPreviousPage
              startCursor
              endCursor
            }
            totalCount
          }
        }
      }
    }
  }
  """

  static let GetTopAssets = """
  query GetTopAssets($timeRange: TimeRangeInput, $limit: Int) {
    analytics {
      health {
        topAssets(timeRange: $timeRange, limit: $limit) {
          artifactHash
          kind
          totalSessions
          watchHours
          durationS
          title
          playbackId
        }
      }
    }
  }
  """

  static let GetUsageAggregates = """
  query GetUsageAggregates(
    $timeRange: TimeRangeInput!
    $granularity: String = "daily"
    $usageTypes: [String!]
  ) {
    usageAggregates(timeRange: $timeRange, granularity: $granularity, usageTypes: $usageTypes) {
      usageType
      periodStart
      periodEnd
      usageValue
      granularity
    }
  }
  """

  static let GetUsageRecords = """
  # Fetch paginated usage records by cluster and usage type for billing analysis
  query GetUsageRecords($timeRange: TimeRangeInput, $first: Int = 50, $after: String) {
    usageRecordsConnection(timeRange: $timeRange, page: { first: $first, after: $after }) {
      edges {
        cursor
        node {
          id
          clusterId
          clusterName
          usageType
          unit
          dimensions
          usageValue
          createdAt
          periodStart
          periodEnd
          granularity
        }
      }
      pageInfo {
        hasNextPage
        hasPreviousPage
        startCursor
        endCursor
      }
      totalCount
    }
  }
  """

  static let GetViewerGeoHourly = """
  # Hourly geographic viewer aggregates (from viewer_geo_hourly MV)
  query GetViewerGeoHourly($timeRange: TimeRangeInput, $first: Int = 100, $after: String) {
    analytics {
      usage {
        streaming {
          viewerGeoHourlyConnection(timeRange: $timeRange, page: { first: $first, after: $after }) {
            edges {
              cursor
              node {
                id
                hour
                countryCode
                viewerCount
                viewerHours
                egressGb
              }
            }
            pageInfo {
              ...PageInfoFields
            }
            totalCount
          }
        }
      }
    }
  }
  """

  static let GetViewerHoursHourly = """
  # Hourly viewer hours aggregates (from viewer_hours_hourly MV)
  query GetViewerHoursHourly(
    $streamId: ID
    $timeRange: TimeRangeInput
    $first: Int = 100
    $after: String
  ) {
    analytics {
      usage {
        streaming {
          viewerHoursHourlyConnection(
            streamId: $streamId
            timeRange: $timeRange
            page: { first: $first, after: $after }
          ) {
            edges {
              cursor
              node {
                id
                hour
                streamId
                countryCode
                uniqueViewers
                totalSessionSeconds
                totalBytes
                viewerHours
                egressGb
              }
            }
            pageInfo {
              ...PageInfoFields
            }
            totalCount
          }
        }
      }
    }
  }
  """

  static let GetViewerSessionsConnection = """
  # Fetch viewer session details for a stream
  query GetViewerSessionsConnection(
    $streamId: ID
    $timeRange: TimeRangeInput
    $first: Int = 50
    $after: String
  ) {
    analytics {
      lifecycle {
        viewerSessionsConnection(
          streamId: $streamId
          timeRange: $timeRange
          page: { first: $first, after: $after }
        ) {
          edges {
            cursor
            node {
              id
              timestamp
              sessionId
              connector
              countryCode
              city
              durationSeconds
              connectionQuality
            }
          }
          pageInfo {
            hasNextPage
            endCursor
          }
          totalCount
        }
      }
    }
  }
  """

  static let GetVodRetention = """
  # VOD retention curve for one artifact: per-bucket watched-seconds (density) and
  # reached-count audience retention (sessions reaching each bucket). Drives the heatmap.
  query GetVodRetention($artifactHash: String!, $timeRange: TimeRangeInput) {
    analytics {
      health {
        vodRetention(artifactHash: $artifactHash, timeRange: $timeRange) {
          bucketWidthS
          assetDurationS
          totalSessions
          points {
            bucketIndex
            secondsWatched
            reached
          }
        }
      }
    }
  }
  """

  static let GetVodUploadStatus = """
  query GetVodUploadStatus($uploadId: ID!) {
    vodUploadStatus(uploadId: $uploadId) {
      ... on VodUploadStatus {
        uploadId
        state
        expiresAt
        retentionUntil
        uploadedParts {
          partNumber
          etag
          sizeBytes
        }
        missingParts
        lastErrorCode
        artifactHash
        playbackId
      }
      ... on ValidationError {
        message
        field
        code
      }
      ... on NotFoundError {
        message
        code
      }
      ... on AuthError {
        message
        code
      }
    }
  }
  """

  static let GetWebhookDeliveriesConnection = """
  # Webhook delivery log, newest first, with optional filters
  query GetWebhookDeliveriesConnection(
    $endpointId: ID
    $statuses: [WebhookDeliveryStatus!]
    $eventType: String
    $eventId: ID
    $createdAfter: Time
    $createdBefore: Time
    $first: Int = 50
    $after: String
  ) {
    webhookDeliveriesConnection(
      endpointId: $endpointId
      statuses: $statuses
      eventType: $eventType
      eventId: $eventId
      createdAfter: $createdAfter
      createdBefore: $createdBefore
      page: { first: $first, after: $after }
    ) {
      edges {
        cursor
        node {
          ...WebhookDeliveryFields
        }
      }
      pageInfo {
        hasNextPage
        hasPreviousPage
        startCursor
        endCursor
      }
      totalCount
    }
  }
  """

  static let GetWebhookDelivery = """
  # Fetch one webhook delivery with every HTTP attempt
  query GetWebhookDelivery($id: ID!) {
    webhookDelivery(id: $id) {
      ...WebhookDeliveryFields
      attemptHistory {
        ...WebhookDeliveryAttemptFields
      }
    }
  }
  """

  static let GetWebhookEndpoint = """
  # Fetch one webhook endpoint
  query GetWebhookEndpoint($id: ID!) {
    webhookEndpoint(id: $id) {
      ...WebhookEndpointFields
    }
  }
  """

  static let GetWebhookEndpointsConnection = """
  # List the tenant's outbound webhook endpoints
  query GetWebhookEndpointsConnection($first: Int = 50, $after: String) {
    webhookEndpointsConnection(page: { first: $first, after: $after }) {
      edges {
        cursor
        node {
          ...WebhookEndpointFields
        }
      }
      pageInfo {
        hasNextPage
        hasPreviousPage
        startCursor
        endCursor
      }
      totalCount
    }
  }
  """

  static let GetWebhookEventTypes = """
  # Public event types a webhook endpoint can subscribe to
  query GetWebhookEventTypes {
    webhookEventTypes
  }
  """

  static let ListVodRetentionAssets = """
  # VOD/clip assets that have retention data in the window — backs the Recent Assets
  # table on the analytics overview. title/playbackId are composed from the catalog
  # and may be null for uncatalogued assets (render the hash client-side).
  query ListVodRetentionAssets($page: ConnectionInput, $timeRange: TimeRangeInput) {
    analytics {
      health {
        vodRetentionAssets(page: $page, timeRange: $timeRange) {
          nodes {
            artifactHash
            totalSessions
            durationS
            lastSeen
            title
            playbackId
          }
          pageInfo {
            hasNextPage
            hasPreviousPage
            startCursor
            endCursor
          }
          totalCount
        }
      }
    }
  }
  """

  static let MediaRetentionPolicy = """
  # Tenant per-class retention defaults + the effective horizons the cascade
  # resolves to today (no per-stream context). Used by the "Storage retention
  # defaults" panel.
  query MediaRetentionPolicy {
    mediaRetentionPolicy {
      keepVodOriginals
      effectiveKeepVodOriginals
      defaultVodRetentionDays
      defaultDvrRetentionDays
      defaultClipRetentionDays
      effectiveVodRetentionDays
      effectiveDvrRetentionDays
      effectiveClipRetentionDays
      bounds {
        maxRecordingRetentionDays
      }
      updatedBy
      updatedAt
    }
  }
  """

  static let PreviewMediaPlacement = """
  query PreviewMediaPlacement($input: PreviewMediaPlacementInput!) {
    previewMediaPlacement(input: $input) {
      __typename
      ... on MediaPlacementPreview {
        scope {
          kind
          streamId
        }
        verb
        revision
        parentRevision
        digest
        reason
        selected {
          ...MediaPlacementCandidateFields
        }
        candidates {
          ...MediaPlacementCandidateFields
        }
        transitions {
          fromGroup
          reason
        }
        observedAt
        expiresAt
        complete
        sourceEvaluated
        activeIngestClusterId
      }
      ... on MediaPlacementError {
        ...MediaPlacementErrorFields
      }
      ... on AuthError {
        message
      }
      ... on NotFoundError {
        message
      }
    }
  }
  """

  static let ResolveIngestDestination = """
  query ResolveIngestDestination($streamKey: String!, $protocol: MediaIngestProtocol) {
    resolveIngestEndpoint(streamKey: $streamKey, protocol: $protocol) {
      primary {
        nodeId
        clusterId
        kind
        baseUrl
        whipUrl
        rtmpUrl
        srtUrl
        mkvUrl
        region
      }
      metadata {
        streamId
      }
    }
  }
  """

  static let ResolvePlaybackFormats = """
  # Playback formats the selected edge serves for one piece of content, with
  # their edge URLs. The dashboard lists the WebSocket and direct formats from
  # here, since those cannot go through Foghorn's /play redirect.
  query ResolvePlaybackFormats($contentId: String!) {
    resolveViewerEndpoint(contentId: $contentId) {
      primary {
        nodeId
        formats {
          outputKey
          protocol
          format
          url
          transport
          kind
        }
      }
    }
  }
  """

  static let ResolveViewerDestination = """
  query ResolveViewerDestination($contentId: String!, $protocol: MediaViewerProtocol) {
    resolveViewerEndpoint(contentId: $contentId, protocol: $protocol) {
      primary {
        nodeId
        baseUrl
        protocol
        url
        outputs
      }
      fallbacks {
        nodeId
        baseUrl
        protocol
        url
        outputs
      }
      metadata {
        contentId
        contentType
        status
        isLive
      }
    }
  }
  """

  static let ResolveViewerEndpoint = """
  # Resolve viewer endpoint for playback
  # Returns optimal node(s) for streaming content to the viewer
  query ResolveViewerEndpoint($contentId: String!) {
    resolveViewerEndpoint(contentId: $contentId) {
      primary {
        ...ViewerEndpointFields
      }
      fallbacks {
        ...ViewerEndpointFields
      }
      metadata {
        ...PlaybackMetadataFields
      }
    }
  }
  """

  static let ReviewClusterMediaConsentChange = """
  query ReviewClusterMediaConsentChange($input: ReviewMediaCapacityConsentInput!) {
    reviewClusterMediaConsentChange(input: $input) {
      __typename
      ... on MediaPlacementReview {
        reviewToken
        digest
        expiresAt
        differences {
          path
          label
          before
          after
        }
        warnings {
          id
          severity
          message
          acknowledgementRequired
        }
        impact {
          affectedStreams
          activePublishers
          complete
          existingSessionsRetained
        }
      }
      ... on MediaPlacementError {
        ...MediaPlacementErrorFields
      }
      ... on AuthError {
        message
      }
      ... on NotFoundError {
        message
      }
    }
  }
  """

  static let ReviewMediaPlacementChange = """
  query ReviewMediaPlacementChange($input: ReviewMediaPlacementChangeInput!) {
    reviewMediaPlacementChange(input: $input) {
      __typename
      ... on MediaPlacementReview {
        reviewToken
        digest
        expiresAt
        differences {
          path
          label
          before
          after
        }
        warnings {
          id
          severity
          message
          acknowledgementRequired
        }
        impact {
          affectedStreams
          activePublishers
          complete
          existingSessionsRetained
        }
      }
      ... on MediaPlacementError {
        ...MediaPlacementErrorFields
      }
      ... on AuthError {
        message
      }
      ... on NotFoundError {
        message
      }
    }
  }
  """

  static let TranscodeLadderPolicy = """
  # Transcode ladders the tenant's plan allows, the plan default and the ladder
  # the tenant's streams and VOD uploads inherit. Used by the stream create and
  # edit dialogs and the tenant transcoding panel.
  query TranscodeLadderPolicy {
    transcodeLadderPolicy {
      ladders {
        name
        displayName
        description
        renditionNames
      }
      planDefault
      tenantLadder
      effectiveLadder
    }
  }
  """

  // MARK: - mutations

  static let AbortVodUpload = """
  mutation AbortVodUpload($uploadId: ID!) {
    abortVodUpload(uploadId: $uploadId) {
      ... on DeleteSuccess {
        success
        deletedId
      }
      ... on NotFoundError {
        message
        code
        resourceType
        resourceId
      }
      ... on AuthError {
        message
        code
      }
    }
  }
  """

  static let AcceptClusterInvite = """
  # Accept a cluster invitation using an invite token
  mutation AcceptClusterInvite($inviteToken: String!) {
    acceptClusterInvite(inviteToken: $inviteToken) {
      ... on ClusterSubscription {
        id
        subscriptionStatus
        approvedAt
      }
      ... on ValidationError {
        message
        code
        field
      }
      ... on NotFoundError {
        message
        code
        resourceType
        resourceId
      }
      ... on AuthError {
        message
        code
      }
    }
  }
  """

  static let AcknowledgeIncident = """
  mutation AcknowledgeIncident($id: ID!) {
    acknowledgeIncident(id: $id) {
      __typename
      ... on Incident {
        ...IncidentFields
      }
      ... on ValidationError {
        ...ValidationErrorFields
      }
      ... on NotFoundError {
        ...NotFoundErrorFields
      }
      ... on AuthError {
        ...AuthErrorFields
      }
    }
  }
  """

  static let AddIncidentNote = """
  mutation AddIncidentNote($id: ID!, $body: String!) {
    addIncidentNote(id: $id, body: $body) {
      __typename
      ... on Incident {
        ...IncidentFields
      }
      ... on ValidationError {
        ...ValidationErrorFields
      }
      ... on NotFoundError {
        ...NotFoundErrorFields
      }
      ... on AuthError {
        ...AuthErrorFields
      }
    }
  }
  """

  static let ApplyClusterMediaConsentChange = """
  mutation ApplyClusterMediaConsentChange($input: ApplyMediaCapacityConsentInput!) {
    applyClusterMediaConsentChange(input: $input) {
      __typename
      ... on MediaCapacityConsentChange {
        ...MediaCapacityConsentChangeFields
      }
      ... on MediaPlacementError {
        ...MediaPlacementErrorFields
      }
      ... on AuthError {
        message
      }
      ... on NotFoundError {
        message
      }
    }
  }
  """

  static let ApplyMediaPlacementChange = """
  mutation ApplyMediaPlacementChange($input: ApplyMediaPlacementChangeInput!) {
    applyMediaPlacementChange(input: $input) {
      __typename
      ... on MediaPlacementChange {
        ...MediaPlacementChangeFields
      }
      ... on MediaPlacementError {
        ...MediaPlacementErrorFields
      }
      ... on AuthError {
        message
      }
      ... on NotFoundError {
        message
      }
    }
  }
  """

  static let ApproveClusterSubscription = """
  # Approve a pending cluster subscription request
  mutation ApproveClusterSubscription($subscriptionId: ID!) {
    approveClusterSubscription(subscriptionId: $subscriptionId) {
      ... on ClusterSubscription {
        id
        subscriptionStatus
        tenantName
        clusterName
      }
      ... on ValidationError {
        message
        code
        field
      }
      ... on NotFoundError {
        message
        code
        resourceType
        resourceId
      }
      ... on AuthError {
        message
        code
      }
    }
  }
  """

  static let AssignIncident = """
  mutation AssignIncident($id: ID!, $assigneeUserId: ID) {
    assignIncident(id: $id, assigneeUserId: $assigneeUserId) {
      __typename
      ... on Incident {
        ...IncidentFields
      }
      ... on ValidationError {
        ...ValidationErrorFields
      }
      ... on NotFoundError {
        ...NotFoundErrorFields
      }
      ... on AuthError {
        ...AuthErrorFields
      }
    }
  }
  """

  static let ChangeBillingTier = """
  mutation ChangeBillingTier($tierId: ID!, $requestId: String, $expectedPlanVersion: Int) {
    changeBillingTier(
      tierId: $tierId
      requestId: $requestId
      expectedPlanVersion: $expectedPlanVersion
    ) {
      ... on ChangeBillingTierPayload {
        success
        message
        appliedTier {
          id
          tierName
          displayName
          tierLevel
        }
        pendingTier {
          id
          tierName
          displayName
          tierLevel
        }
        effectiveAt
        planChoiceVersion
      }
      ... on ValidationError {
        message
        field
        code
      }
      ... on AuthError {
        message
        code
      }
    }
  }
  """

  static let ChangePassword = """
  mutation ChangePassword($currentPassword: String!, $newPassword: String!) {
    changePassword(currentPassword: $currentPassword, newPassword: $newPassword) {
      __typename
      ... on ChangePasswordPayload {
        success
        revokedCount
      }
      ... on ValidationError {
        message
        field
        code
      }
      ... on AuthError {
        ...AuthErrorFields
      }
    }
  }
  """

  static let CompleteVodUpload = """
  mutation CompleteVodUpload($input: CompleteVodUploadInput!) {
    completeVodUpload(input: $input) {
      ... on VodAsset {
        id
        artifactHash
        playbackId
        title
        description
        filename
        status
        storageLocation
        sizeBytes
        durationMs
        resolution
        videoCodec
        audioCodec
        bitrateKbps
        createdAt
        updatedAt
        expiresAt
        errorMessage
        processingWaitReason
      }
      ... on ValidationError {
        message
        field
        code
      }
      ... on NotFoundError {
        message
        code
        resourceType
        resourceId
      }
      ... on AuthError {
        message
        code
      }
    }
  }
  """

  static let ConfirmFreeCancellation = """
  mutation ConfirmFreeCancellation(
    $tierId: ID!
    $quotedAt: Time!
    $fingerprint: String!
    $requestId: String
    $expectedPlanVersion: Int
  ) {
    confirmFreeCancellation(
      tierId: $tierId
      quotedAt: $quotedAt
      fingerprint: $fingerprint
      requestId: $requestId
      expectedPlanVersion: $expectedPlanVersion
    ) {
      ... on ChangeBillingTierPayload {
        success
        message
        appliedTier {
          id
          tierName
          displayName
          tierLevel
        }
        pendingTier {
          id
          tierName
          displayName
          tierLevel
        }
        effectiveAt
        planChoiceVersion
      }
      ... on ValidationError {
        message
        field
        code
      }
      ... on AuthError {
        message
        code
      }
    }
  }
  """

  static let CreateAPIToken = """
  # Create a new developer API token for programmatic access
  mutation CreateAPIToken($input: CreateDeveloperTokenInput!) {
    createDeveloperToken(input: $input) {
      __typename
      ... on DeveloperToken {
        id
        tokenName
        tokenValue
        permissions
        status
        expiresAt
        lastUsedAt
        createdAt
      }
      ... on ValidationError {
        ...ValidationErrorFields
      }
      ... on RateLimitError {
        ...RateLimitErrorFields
      }
      ... on AuthError {
        ...AuthErrorFields
      }
    }
  }
  """

  static let CreateCardTopup = """
  mutation CreateCardTopup($input: CreateCardTopupInput!) {
    createCardTopup(input: $input) {
      topupId
      checkoutUrl
      expiresAt
      amountCents
      currency
      conversion {
        originalAmountCents
        originalCurrency
        eurAmountCents
        unitsPerEur
        source
        referenceDate
      }
    }
  }
  """

  static let CreateClip = """
  # Create a new clip from a stream recording
  mutation CreateClip($input: CreateClipInput!) {
    createClip(input: $input) {
      __typename
      ... on Clip {
        ...ClipFields
      }
      ... on ValidationError {
        ...ValidationErrorFields
      }
      ... on NotFoundError {
        ...NotFoundErrorFields
      }
      ... on AuthError {
        ...AuthErrorFields
      }
    }
  }
  """

  static let CreateConversation = """
  mutation CreateConversation($input: CreateConversationInput!) {
    createConversation(input: $input) {
      ... on Conversation {
        id
        subject
        status
        unreadCount
        createdAt
        updatedAt
      }
      ... on ValidationError {
        message
        code
      }
    }
  }
  """

  static let CreateCryptoTopup = """
  mutation CreateCryptoTopup($input: CreateCryptoTopupInput!) {
    createCryptoTopup(input: $input) {
      topupId
      depositAddress
      asset
      assetSymbol
      expectedAmountCents
      expiresAt
      expectedAmountBaseUnits
      expectedAmountToken
      quotedPriceUsd
      quoteSource
      quotedAt
      network
      conversion {
        originalAmountCents
        originalCurrency
        eurAmountCents
        unitsPerEur
        source
        referenceDate
      }
    }
  }
  """

  static let CreateEdgeCluster = """
  # Create a new self-hosted edge cluster with bootstrap material.
  mutation CreateEdgeCluster($input: CreateEdgeClusterInput!) {
    createEdgeCluster(input: $input) {
      __typename
      ... on CreateEdgeClusterResponse {
        cluster {
          ...ClusterFields
        }
        bootstrapToken {
          ...BootstrapTokenFields
        }
        foghornAddr
      }
      ... on ValidationError {
        ...ValidationErrorFields
      }
      ... on AuthError {
        ...AuthErrorFields
      }
    }
  }
  """

  static let CreateEnrollmentToken = """
  # Issue a bootstrap token for adding another edge node to a cluster.
  mutation CreateEnrollmentToken($clusterId: ID!, $name: String, $ttl: String) {
    createEnrollmentToken(clusterId: $clusterId, name: $name, ttl: $ttl) {
      __typename
      ... on CreateEnrollmentTokenResponse {
        bootstrapToken {
          ...BootstrapTokenFields
        }
      }
      ... on ValidationError {
        ...ValidationErrorFields
      }
      ... on AuthError {
        ...AuthErrorFields
      }
    }
  }
  """

  static let CreateMediaDownload = """
  mutation CreateMediaDownload($id: ID!) {
    createMediaDownload(id: $id) {
      ... on MediaDownload {
        url
        expiresAt
        sizeBytes
        filename
      }
      ... on ValidationError {
        message
        field
        code
      }
      ... on NotFoundError {
        message
        code
        resourceType
        resourceId
      }
      ... on AuthError {
        message
        code
      }
    }
  }
  """

  static let CreateMollieFirstPayment = """
  mutation CreateMollieFirstPayment($tierId: ID!, $method: String!, $redirectUrl: String!) {
    createMollieFirstPayment(tierId: $tierId, method: $method, redirectUrl: $redirectUrl) {
      __typename
      ... on MollieFirstPayment {
        paymentId
        customerId
        paymentUrl
      }
      ... on ValidationError {
        message
        field
        code
      }
      ... on NotFoundError {
        message
      }
      ... on AuthError {
        message
        code
      }
    }
  }
  """

  static let CreateMollieSubscription = """
  mutation CreateMollieSubscription($tierId: ID!, $mandateId: String!, $description: String) {
    createMollieSubscription(tierId: $tierId, mandateId: $mandateId, description: $description) {
      __typename
      ... on MollieSubscription {
        subscriptionId
        status
        nextPaymentDate
      }
      ... on ValidationError {
        message
        field
        code
      }
      ... on NotFoundError {
        message
      }
      ... on AuthError {
        message
        code
      }
    }
  }
  """

  static let CreatePayment = """
  # Create a new payment transaction
  mutation CreatePayment($input: CreatePaymentInput!) {
    createPayment(input: $input) {
      __typename
      ... on Payment {
        id
        paymentUrl
        walletAddress
        amount
        currency
        method
        status
        expiresAt
        qrCode
        expectedAmountBaseUnits
        expectedAmountToken
        quotedPriceUsd
        quoteSource
        assetSymbol
        network
        quotedAt
        createdAt
        conversion {
          originalAmountCents
          originalCurrency
          eurAmountCents
          unitsPerEur
          source
          referenceDate
        }
      }
      ... on ValidationError {
        ...ValidationErrorFields
      }
      ... on AuthError {
        ...AuthErrorFields
      }
    }
  }
  """

  static let CreatePushTarget = """
  # Create a new multistream push target for a stream
  mutation CreatePushTarget($streamId: ID!, $input: CreatePushTargetInput!) {
    createPushTarget(streamId: $streamId, input: $input) {
      ...PushTargetFields
    }
  }
  """

  static let CreateSigningKey = """
  # Create a new playback signing key. Private key is returned exactly once.
  mutation CreateSigningKey($input: CreateSigningKeyInput!) {
    createSigningKey(input: $input) {
      __typename
      ... on CreateSigningKeySuccess {
        privateKeyPem
        signingKey {
          ...SigningKeyFields
        }
      }
      ... on ValidationError {
        ...ValidationErrorFields
      }
      ... on RateLimitError {
        ...RateLimitErrorFields
      }
      ... on AuthError {
        ...AuthErrorFields
      }
    }
  }
  """

  static let CreateStream = """
  # Create a new stream with the specified name and settings
  mutation CreateStream($input: CreateStreamInput!) {
    createStream(input: $input) {
      __typename
      ... on Stream {
        ...StreamCoreFields
        metrics {
          ...StreamMetricsFields
        }
      }
      ... on ValidationError {
        ...ValidationErrorFields
      }
      ... on AuthError {
        ...AuthErrorFields
      }
    }
  }
  """

  static let CreateStripeBillingPortal = """
  # Open the Stripe customer portal to update the payment method of a Stripe subscription.
  mutation CreateStripeBillingPortal($returnUrl: String!) {
    createStripeBillingPortal(returnUrl: $returnUrl) {
      __typename
      ... on StripeBillingPortalSession {
        portalUrl
      }
      ... on ValidationError {
        message
        field
        code
      }
      ... on NotFoundError {
        message
      }
      ... on AuthError {
        message
        code
      }
    }
  }
  """

  static let CreateStripeCheckout = """
  mutation CreateStripeCheckout(
    $tierId: ID!
    $billingPeriod: String!
    $successUrl: String!
    $cancelUrl: String!
  ) {
    createStripeCheckout(
      tierId: $tierId
      billingPeriod: $billingPeriod
      successUrl: $successUrl
      cancelUrl: $cancelUrl
    ) {
      __typename
      ... on StripeCheckoutSession {
        sessionId
        checkoutUrl
      }
      ... on ValidationError {
        message
        field
        code
      }
      ... on NotFoundError {
        message
      }
      ... on AuthError {
        message
        code
      }
    }
  }
  """

  static let CreateVodOriginalDownload = """
  mutation CreateVodOriginalDownload($id: ID!) {
    createVodOriginalDownload(id: $id) {
      ... on VodOriginalDownload {
        url
        expiresAt
        sizeBytes
        filename
      }
      ... on ValidationError {
        message
        field
        code
      }
      ... on NotFoundError {
        message
        code
        resourceType
        resourceId
      }
      ... on AuthError {
        message
        code
      }
    }
  }
  """

  static let CreateVodUpload = """
  mutation CreateVodUpload($input: CreateVodUploadInput!) {
    createVodUpload(input: $input) {
      ... on VodUploadSession {
        id
        artifactId
        artifactHash
        playbackId
        partSize
        parts {
          partNumber
          presignedUrl
        }
        expiresAt
        keepOriginal
      }
      ... on ValidationError {
        message
        field
        code
      }
      ... on AuthError {
        message
        code
      }
    }
  }
  """

  static let CreateWebhookEndpoint = """
  # Create an outbound webhook endpoint; the signing secret is returned only here
  mutation CreateWebhookEndpoint($input: CreateWebhookEndpointInput!) {
    createWebhookEndpoint(input: $input) {
      __typename
      ... on WebhookEndpointSecret {
        secret
        endpoint {
          ...WebhookEndpointFields
        }
      }
      ... on ValidationError {
        ...ValidationErrorFields
      }
      ... on AuthError {
        ...AuthErrorFields
      }
    }
  }
  """

  static let DeleteClip = """
  # Delete a clip by its ID
  mutation DeleteClip($id: ID!) {
    deleteClip(id: $id) {
      __typename
      ... on DeleteSuccess {
        ...DeleteSuccessFields
      }
      ... on NotFoundError {
        ...NotFoundErrorFields
      }
      ... on AuthError {
        ...AuthErrorFields
      }
    }
  }
  """

  static let DeleteDVR = """
  # Delete a DVR recording by its hash
  mutation DeleteDVR($dvrHash: ID!) {
    deleteDVR(dvrHash: $dvrHash) {
      ... on DeleteSuccess {
        ...DeleteSuccessFields
      }
      ... on NotFoundError {
        ...NotFoundErrorFields
      }
      ... on AuthError {
        ...AuthErrorFields
      }
    }
  }
  """

  static let DeletePushTarget = """
  # Delete a multistream push target
  mutation DeletePushTarget($id: ID!) {
    deletePushTarget(id: $id) {
      ...DeleteSuccessFields
    }
  }
  """

  static let DeleteSkipperConversation = """
  mutation DeleteSkipperConversation($id: ID!) {
    deleteSkipperConversation(id: $id)
  }
  """

  static let DeleteStream = """
  # Delete a stream by its ID
  mutation DeleteStream($id: ID!) {
    deleteStream(id: $id) {
      __typename
      ... on DeleteSuccess {
        ...DeleteSuccessFields
      }
      ... on NotFoundError {
        ...NotFoundErrorFields
      }
      ... on AuthError {
        ...AuthErrorFields
      }
    }
  }
  """

  static let DeleteVodAsset = """
  mutation DeleteVodAsset($id: ID!) {
    deleteVodAsset(id: $id) {
      ... on DeleteSuccess {
        success
        deletedId
      }
      ... on NotFoundError {
        message
        code
        resourceType
        resourceId
      }
      ... on AuthError {
        message
        code
      }
    }
  }
  """

  static let DeleteVodOriginal = """
  mutation DeleteVodOriginal($id: ID!) {
    deleteVodOriginal(id: $id) {
      ... on DeleteSuccess {
        success
        deletedId
      }
      ... on ValidationError {
        message
        field
        code
      }
      ... on NotFoundError {
        message
        code
        resourceType
        resourceId
      }
      ... on AuthError {
        message
        code
      }
    }
  }
  """

  static let DeleteWebhookEndpoint = """
  # Delete a webhook endpoint with its secrets and delivery log
  mutation DeleteWebhookEndpoint($id: ID!) {
    deleteWebhookEndpoint(id: $id) {
      __typename
      ... on DeleteSuccess {
        ...DeleteSuccessFields
      }
      ... on NotFoundError {
        ...NotFoundErrorFields
      }
      ... on AuthError {
        ...AuthErrorFields
      }
    }
  }
  """

  static let DisableWebhookEndpoint = """
  # Disable a webhook endpoint and skip its pending deliveries
  mutation DisableWebhookEndpoint($id: ID!) {
    disableWebhookEndpoint(id: $id) {
      __typename
      ... on WebhookEndpoint {
        ...WebhookEndpointFields
      }
      ... on NotFoundError {
        ...NotFoundErrorFields
      }
      ... on AuthError {
        ...AuthErrorFields
      }
    }
  }
  """

  static let DisconnectIngest = """
  mutation DisconnectIngest($streamId: ID!) {
    disconnectIngest(streamId: $streamId) {
      __typename
      ... on IngestDisconnectSuccess {
        streamId
        stopRequested
      }
      ... on ValidationError {
        message
      }
      ... on NotFoundError {
        message
      }
      ... on AuthError {
        message
      }
    }
  }
  """

  static let EnablePrepaidUsage = """
  mutation EnablePrepaidUsage {
    enablePrepaidUsage {
      activated
      awaitingFunds
      tierName
      billingModel
    }
  }
  """

  static let EnableWebhookEndpoint = """
  # Enable a disabled webhook endpoint
  mutation EnableWebhookEndpoint($id: ID!) {
    enableWebhookEndpoint(id: $id) {
      __typename
      ... on WebhookEndpoint {
        ...WebhookEndpointFields
      }
      ... on NotFoundError {
        ...NotFoundErrorFields
      }
      ... on AuthError {
        ...AuthErrorFields
      }
    }
  }
  """

  static let GetCryptoTopupStatus = """
  mutation GetCryptoTopupStatus($topupId: ID!) {
    cryptoTopupStatus(topupId: $topupId) {
      id
      depositAddress
      asset
      status
      txHash
      confirmations
      receivedAmountBaseUnits
      receivedAmountToken
      creditedAmountCents
      creditedAmountCurrency
      quoteSource
      network
      expiresAt
      detectedAt
      completedAt
      conversion {
        originalAmountCents
        originalCurrency
        eurAmountCents
        unitsPerEur
        source
        referenceDate
      }
    }
  }
  """

  static let ImportVodAsset = """
  mutation ImportVodAsset($input: ImportVodAssetInput!) {
    importVodAsset(input: $input) {
      ... on VodAsset {
        id
        artifactHash
        playbackId
        title
        description
        filename
        status
        createdAt
        updatedAt
        errorMessage
        processingWaitReason
      }
      ... on ValidationError {
        message
        field
        code
      }
      ... on AuthError {
        message
        code
      }
    }
  }
  """

  static let LinkEmail = """
  mutation LinkEmail($input: LinkEmailInput!) {
    linkEmail(input: $input) {
      ... on LinkEmailPayload {
        success
        message
        verificationSent
      }
      ... on ValidationError {
        message
        field
      }
      ... on AuthError {
        message
        code
      }
    }
  }
  """

  static let LinkWallet = """
  mutation LinkWallet($input: WalletLoginInput!) {
    linkWallet(input: $input) {
      ... on WalletIdentity {
        id
        address
        createdAt
        lastAuthAt
      }
      ... on ValidationError {
        message
        field
      }
      ... on AuthError {
        message
        code
      }
    }
  }
  """

  static let MarkSkipperReportsRead = """
  mutation MarkSkipperReportsRead($ids: [ID!]) {
    markSkipperReportsRead(ids: $ids)
  }
  """

  static let OpenMistAdminSession = """
  # Open the MistServer admin UI on a specific edge node. The webapp
  # submits `sessionToken` as a hidden POST form field to `postUrl` in a
  # new tab — keeping the token out of URLs/referrers/access logs. Auth
  # is ownership-bound: only owner/admin users in the infrastructure owner
  # tenant can open it; platform_operator-grant holders are break-glass.
  mutation OpenMistAdminSession($input: OpenMistAdminSessionInput!) {
    openMistAdminSession(input: $input) {
      ... on MistAdminSession {
        postUrl
        sessionToken
        expiresAt
      }
      ... on ValidationError {
        message
        field
      }
      ... on NotFoundError {
        message
      }
      ... on AuthError {
        message
      }
    }
  }
  """

  static let PlatformAdjustBalance = """
  mutation PlatformAdjustBalance(
    $tenantId: ID!
    $amountCents: Int!
    $reason: String!
    $referenceId: ID!
    $separateFromRefundId: ID
  ) {
    platformAdjustBalance(
      tenantId: $tenantId
      amountCents: $amountCents
      reason: $reason
      referenceId: $referenceId
      separateFromRefundId: $separateFromRefundId
    ) {
      id
      amountCents
      balanceAfterCents
      description
    }
  }
  """

  static let PlatformAssignBillingTier = """
  mutation PlatformAssignBillingTier($tenantId: ID!, $tierName: String!, $reason: String!) {
    platformAssignBillingTier(tenantId: $tenantId, tierName: $tierName, reason: $reason) {
      subscriptionId
      tierName
      billingModel
      changed
    }
  }
  """

  static let PlatformAssignBillingTierWithReview = """
  mutation PlatformAssignBillingTierWithReview(
    $tenantId: ID!
    $tierName: String!
    $reason: String!
    $quotedAt: Time!
    $fingerprint: String!
  ) {
    platformAssignBillingTierWithReview(
      tenantId: $tenantId
      tierName: $tierName
      reason: $reason
      quotedAt: $quotedAt
      fingerprint: $fingerprint
    ) {
      subscriptionId
      tierName
      billingModel
      changed
    }
  }
  """

  static let PlatformDisableAutomaticTopup = """
  mutation PlatformDisableAutomaticTopup($tenantId: ID!, $reason: String!) {
    platformDisableAutomaticTopup(tenantId: $tenantId, reason: $reason) {
      enabled
      thresholdEurCents
      netAmountMinor
      monthlyGrossLimitMinor
      currency
      pausedReason
      monthlyReservedOrSpentMinor
      available
      unavailableReason
      consentVersion
    }
  }
  """

  static let PlatformPreviewBillingTier = """
  mutation PlatformPreviewBillingTier($tenantId: ID!, $tierName: String!, $reason: String!) {
    platformPreviewBillingTier(tenantId: $tenantId, tierName: $tierName, reason: $reason) {
      quotedAt
      expiresAt
      fingerprint
      effectsJson
    }
  }
  """

  static let PlatformRecoverCheckout = """
  mutation PlatformRecoverCheckout(
    $tenantId: ID!
    $reservationId: ID!
    $reason: String!
    $confirmed: Boolean!
  ) {
    platformRecoverCheckout(
      tenantId: $tenantId
      reservationId: $reservationId
      reason: $reason
      confirmed: $confirmed
    ) {
      provider
      status
      amountCents
      currency
      amountKnown
      outcome
      detail
      auditId
    }
  }
  """

  static let PlatformRefundInvoice = """
  mutation PlatformRefundInvoice(
    $tenantId: ID!
    $invoiceId: ID!
    $requestId: ID!
    $reason: String!
    $confirmed: Boolean!
    $fingerprint: String!
  ) {
    platformRefundInvoice(
      tenantId: $tenantId
      invoiceId: $invoiceId
      requestId: $requestId
      reason: $reason
      confirmed: $confirmed
      fingerprint: $fingerprint
    ) {
      requestId
      invoiceId
      provider
      amountMinor
      currency
      status
      fingerprint
      detail
      providerRefundId
    }
  }
  """

  static let PlatformSetEntitlements = """
  mutation PlatformSetEntitlements($tenantId: ID!, $input: UpdateSubscriptionCustomTermsInput!) {
    updateSubscriptionCustomTerms(tenantId: $tenantId, input: $input) {
      id
      entitlementOverrides {
        key
        value
      }
    }
  }
  """

  static let PreviewFreeCancellation = """
  mutation PreviewFreeCancellation($tierId: ID!) {
    previewFreeCancellation(tierId: $tierId) {
      quotedAt
      expiresAt
      effectiveAt
      fingerprint
      dueNowMinor
      refundNowMinor
      walletCreditNowMinor
      currency
      futureUsageMessage
    }
  }
  """

  static let PromoteToPaid = """
  mutation PromoteToPaid($tierId: ID!) {
    promoteToPaid(tierId: $tierId) {
      ... on PromoteToPaidPayload {
        success
        message
        newBillingModel
        creditBalanceCents
      }
      ... on ValidationError {
        message
        field
        code
      }
      ... on AuthError {
        message
        code
      }
    }
  }
  """

  static let RefreshStreamKey = """
  # Regenerate a new stream key for a stream
  mutation RefreshStreamKey($id: ID!, $endActiveSession: Boolean = false) {
    refreshStreamKey(id: $id, endActiveSession: $endActiveSession) {
      __typename
      ... on Stream {
        id
        name
        description
        streamKey
        playbackId
        record
        createdAt
        updatedAt
        ingest {
          state
          isLive
          sessionId
          connectedAt
          liveSince
          endedAt
          resumableUntil
        }
      }
      ... on ValidationError {
        ...ValidationErrorFields
      }
      ... on NotFoundError {
        ...NotFoundErrorFields
      }
      ... on AuthError {
        ...AuthErrorFields
      }
    }
  }
  """

  static let RejectClusterSubscription = """
  # Reject a pending cluster subscription request
  mutation RejectClusterSubscription($subscriptionId: ID!, $reason: String) {
    rejectClusterSubscription(subscriptionId: $subscriptionId, reason: $reason) {
      ... on ClusterSubscription {
        id
        subscriptionStatus
        tenantName
        clusterName
      }
      ... on ValidationError {
        message
        code
        field
      }
      ... on NotFoundError {
        message
        code
        resourceType
        resourceId
      }
      ... on AuthError {
        message
        code
      }
    }
  }
  """

  static let RenameAuthSession = """
  mutation RenameAuthSession($id: ID!, $label: String!) {
    renameAuthSession(id: $id, label: $label) {
      __typename
      ... on AuthSession {
        ...AuthSessionFields
      }
      ... on ValidationError {
        message
        field
        code
      }
      ... on AuthError {
        ...AuthErrorFields
      }
      ... on NotFoundError {
        message
        code
      }
    }
  }
  """

  static let ReplayWebhookDeliveries = """
  # Replay the failed and skipped deliveries of one endpoint in a time range
  mutation ReplayWebhookDeliveries($endpointId: ID!, $createdAfter: Time!, $createdBefore: Time!) {
    replayWebhookDeliveries(
      endpointId: $endpointId
      createdAfter: $createdAfter
      createdBefore: $createdBefore
    ) {
      __typename
      ... on WebhookReplayResult {
        replayedCount
        hasMore
      }
      ... on ValidationError {
        ...ValidationErrorFields
      }
      ... on NotFoundError {
        ...NotFoundErrorFields
      }
      ... on AuthError {
        ...AuthErrorFields
      }
    }
  }
  """

  static let ReplayWebhookDelivery = """
  # Send a finished webhook delivery again under the same ID
  mutation ReplayWebhookDelivery($id: ID!) {
    replayWebhookDelivery(id: $id) {
      __typename
      ... on WebhookDelivery {
        ...WebhookDeliveryFields
      }
      ... on ValidationError {
        ...ValidationErrorFields
      }
      ... on NotFoundError {
        ...NotFoundErrorFields
      }
      ... on AuthError {
        ...AuthErrorFields
      }
    }
  }
  """

  static let RequestClusterSubscription = """
  # Request to subscribe to a cluster (with optional invite token)
  mutation RequestClusterSubscription($clusterId: ID!, $inviteToken: String) {
    requestClusterSubscription(clusterId: $clusterId, inviteToken: $inviteToken) {
      ... on ClusterSubscription {
        id
        subscriptionStatus
        clusterName
      }
      ... on ValidationError {
        message
        code
        field
      }
      ... on NotFoundError {
        message
        code
        resourceType
        resourceId
      }
      ... on AuthError {
        message
        code
      }
    }
  }
  """

  static let ResetMediaRetentionOverride = """
  # Clear a per-asset retention override. Recomputes the horizon from the
  # tenant default (or tier entitlement when no tenant default is set) and
  # pushes the new horizon into Foghorn.
  mutation ResetMediaRetentionOverride($input: ResetMediaRetentionOverrideInput!) {
    resetMediaRetentionOverride(input: $input) {
      ... on EffectiveRetention {
        retentionDays
        retentionUntil
        source
      }
      ... on ValidationError {
        message
        field
      }
      ... on NotFoundError {
        message
      }
      ... on AuthError {
        message
      }
    }
  }
  """

  static let ResolveIncident = """
  mutation ResolveIncident($id: ID!) {
    resolveIncident(id: $id) {
      __typename
      ... on Incident {
        ...IncidentFields
      }
      ... on ValidationError {
        ...ValidationErrorFields
      }
      ... on NotFoundError {
        ...NotFoundErrorFields
      }
      ... on AuthError {
        ...AuthErrorFields
      }
    }
  }
  """

  static let RevokeAPIToken = """
  # Revoke a developer API token by its ID
  mutation RevokeAPIToken($id: ID!) {
    revokeDeveloperToken(id: $id) {
      __typename
      ... on DeleteSuccess {
        ...DeleteSuccessFields
      }
      ... on NotFoundError {
        ...NotFoundErrorFields
      }
      ... on AuthError {
        ...AuthErrorFields
      }
    }
  }
  """

  static let RevokeAuthSession = """
  mutation RevokeAuthSession($id: ID!) {
    revokeAuthSession(id: $id) {
      __typename
      ... on RevokeAuthSessionPayload {
        success
        current
      }
      ... on ValidationError {
        message
        field
        code
      }
      ... on AuthError {
        ...AuthErrorFields
      }
      ... on NotFoundError {
        message
        code
      }
    }
  }
  """

  static let RevokeOtherAuthSessions = """
  mutation RevokeOtherAuthSessions {
    revokeOtherAuthSessions {
      __typename
      ... on RevokeOtherAuthSessionsPayload {
        revokedCount
      }
      ... on ValidationError {
        message
        field
        code
      }
      ... on AuthError {
        ...AuthErrorFields
      }
    }
  }
  """

  static let RevokeSigningKey = """
  # Revoke a playback signing key by ID
  mutation RevokeSigningKey($id: ID!) {
    revokeSigningKey(id: $id) {
      __typename
      ... on SigningKey {
        ...SigningKeyFields
      }
      ... on NotFoundError {
        ...NotFoundErrorFields
      }
      ... on AuthError {
        ...AuthErrorFields
      }
    }
  }
  """

  static let RotateWebhookEndpointSecret = """
  # Replace a webhook endpoint's signing secret; the new secret is returned only here
  mutation RotateWebhookEndpointSecret($id: ID!, $revokePrevious: Boolean = false) {
    rotateWebhookEndpointSecret(id: $id, revokePrevious: $revokePrevious) {
      __typename
      ... on WebhookEndpointSecret {
        secret
        endpoint {
          ...WebhookEndpointFields
        }
      }
      ... on NotFoundError {
        ...NotFoundErrorFields
      }
      ... on AuthError {
        ...AuthErrorFields
      }
    }
  }
  """

  static let SendMessage = """
  mutation SendMessage($input: SendMessageInput!) {
    sendMessage(input: $input) {
      ... on Message {
        id
        conversationId
        content
        sender
        createdAt
      }
      ... on ValidationError {
        message
        code
      }
      ... on NotFoundError {
        message
        code
        resourceType
        resourceId
      }
    }
  }
  """

  static let SetAutomaticTopup = """
  mutation SetAutomaticTopup($input: SetAutomaticTopupInput!) {
    setAutomaticTopup(input: $input) {
      enabled
      thresholdEurCents
      netAmountMinor
      monthlyGrossLimitMinor
      currency
      pausedReason
      monthlyReservedOrSpentMinor
      available
      unavailableReason
      consentVersion
      revision
    }
  }
  """

  static let SetMediaRetentionPolicy = """
  # Set the tenant per-class retention default. targetType picks the column
  # (VOD, DVR, or CLIP); days is the value (0 = keep forever on uncapped
  # tiers); clear = true NULLs the column so the tenant inherits the system
  # default.
  mutation SetMediaRetentionPolicy($input: SetMediaRetentionPolicyInput!) {
    setMediaRetentionPolicy(input: $input) {
      ... on MediaRetentionPolicy {
        keepVodOriginals
        effectiveKeepVodOriginals
        defaultVodRetentionDays
        defaultDvrRetentionDays
        defaultClipRetentionDays
        effectiveVodRetentionDays
        effectiveDvrRetentionDays
        effectiveClipRetentionDays
        bounds {
          maxRecordingRetentionDays
        }
        updatedBy
        updatedAt
      }
      ... on ValidationError {
        message
        field
      }
      ... on AuthError {
        message
      }
    }
  }
  """

  static let SetNodeCapacity = """
  mutation SetNodeCapacity($input: SetNodeCapacityInput!) {
    setNodeCapacity(input: $input) {
      __typename
      ... on InfrastructureNode {
        id
        nodeId
        capacity {
          ...NodeCapacityFields
        }
      }
      ... on ValidationError {
        message
        field
      }
      ... on NotFoundError {
        message
      }
      ... on AuthError {
        message
      }
    }
  }
  """

  static let SetNodeMode = """
  # Set a node's operational mode. Drains/maintenance bleed traffic away;
  # NORMAL re-admits the node to routing. Reason is recorded in Foghorn's
  # audit trail and defaults to the calling user when omitted.
  mutation SetNodeMode($input: SetNodeModeInput!) {
    setNodeMode(input: $input) {
      ... on InfrastructureNode {
        id
        nodeId
        nodeName
        effectiveMode
        routingImpactPreview {
          activeStreams
          activeViewers
        }
      }
      ... on ValidationError {
        message
        field
      }
      ... on NotFoundError {
        message
      }
      ... on AuthError {
        message
      }
    }
  }
  """

  static let SetPlaybackPolicy = """
  # Set or clear the playback policy on a stream / vod_asset / clip / recording.
  # Exactly one of streamId, vodAssetId, clipId, or dvrRecordingId must be provided.
  mutation SetPlaybackPolicy($input: SetPlaybackPolicyInput!) {
    setPlaybackPolicy(input: $input) {
      __typename
      ... on Stream {
        id
        playbackPolicy {
          ...PlaybackPolicyFields
        }
      }
      ... on VodAsset {
        id
        playbackPolicy {
          ...PlaybackPolicyFields
        }
      }
      ... on Clip {
        id
        playbackPolicy {
          ...PlaybackPolicyFields
        }
      }
      ... on DVRRequest {
        recordingId: id
        dvrHash
        playbackPolicy {
          ...PlaybackPolicyFields
        }
      }
      ... on ValidationError {
        ...ValidationErrorFields
      }
      ... on NotFoundError {
        ...NotFoundErrorFields
      }
      ... on AuthError {
        ...AuthErrorFields
      }
    }
  }
  """

  static let SetPreferredCluster = """
  # Set the tenant's preferred cluster for routing decisions
  mutation SetPreferredCluster($clusterId: ID!) {
    setPreferredCluster(clusterId: $clusterId) {
      ... on Cluster {
        id
        clusterId
        clusterName
      }
      ... on ValidationError {
        message
        code
        field
      }
      ... on NotFoundError {
        message
        code
        resourceType
        resourceId
      }
      ... on AuthError {
        message
        code
      }
    }
  }
  """

  static let SetStreamRetentionOverrides = """
  # Write per-stream DVR / clip retention overrides for a single stream.
  # Each pair (value, clear flag) governs one column independently: clear
  # takes precedence; otherwise a non-null value writes it (0 = no
  # auto-expire, >0 = days, clamped to the tier cap); otherwise the column
  # is left alone.
  mutation SetStreamRetentionOverrides($input: SetStreamRetentionOverridesInput!) {
    setStreamRetentionOverrides(input: $input) {
      ... on StreamRetentionOverrides {
        streamId
        dvrRetentionDaysOverride
        clipRetentionDaysOverride
      }
      ... on ValidationError {
        message
        field
      }
      ... on NotFoundError {
        message
      }
      ... on AuthError {
        message
      }
    }
  }
  """

  static let SetTranscodeLadderPolicy = """
  # Set the transcode ladder the tenant's streams and VOD uploads inherit; an
  # empty ladder returns to the plan default.
  mutation SetTranscodeLadderPolicy($input: SetTranscodeLadderPolicyInput!) {
    setTranscodeLadderPolicy(input: $input) {
      ... on TranscodeLadderPolicy {
        ladders {
          name
          displayName
          description
          renditionNames
        }
        planDefault
        tenantLadder
        effectiveLadder
      }
      ... on ValidationError {
        message
        field
      }
      ... on AuthError {
        message
      }
    }
  }
  """

  static let SetVodOriginalPolicy = """
  mutation SetVodOriginalPolicy($keepVodOriginals: Boolean) {
    setVodOriginalPolicy(keepVodOriginals: $keepVodOriginals) {
      ... on MediaRetentionPolicy {
        keepVodOriginals
        effectiveKeepVodOriginals
        defaultVodRetentionDays
        defaultDvrRetentionDays
        defaultClipRetentionDays
        effectiveVodRetentionDays
        effectiveDvrRetentionDays
        effectiveClipRetentionDays
        bounds {
          maxRecordingRetentionDays
        }
        updatedBy
        updatedAt
      }
      ... on ValidationError {
        message
        field
        code
      }
      ... on AuthError {
        message
        code
      }
    }
  }
  """

  static let StartCardVerification = """
  mutation StartCardVerification($successUrl: String, $cancelUrl: String) {
    startCardVerification(successUrl: $successUrl, cancelUrl: $cancelUrl) {
      checkoutUrl
      sessionId
    }
  }
  """

  static let StartDVR = """
  # Start DVR recording for a stream.
  mutation StartDVR($streamId: ID!) {
    startDVR(streamId: $streamId) {
      __typename
      ... on DVRRequest {
        ...DVRRequestFields
      }
      ... on ValidationError {
        ...ValidationErrorFields
      }
      ... on NotFoundError {
        ...NotFoundErrorFields
      }
      ... on AuthError {
        ...AuthErrorFields
      }
    }
  }
  """

  static let SubscribeToCluster = """
  # Subscribe to real-time updates from a cluster
  mutation SubscribeToCluster($clusterId: ID!) {
    subscribeToCluster(clusterId: $clusterId)
  }
  """

  static let TestPlaybackAccess = """
  # Dry-run the playback policy evaluator. Mutation (not query) because webhook
  # policies fire a real outbound HTTPS request to the customer URL when
  # fireWebhook=true; customer endpoints may log, rate-limit, or trigger side
  # effects from that request.
  mutation TestPlaybackAccess($input: TestPlaybackAccessInput!) {
    testPlaybackAccess(input: $input) {
      ... on PlaybackAccessDecision {
        allowed
        policyType
        reason
        detail
        kid
        claimsJson
        webhookStatus
        webhookLatencyMs
        resolvedInternalName
      }
      ... on ValidationError {
        message
        field
      }
      ... on NotFoundError {
        message
      }
      ... on AuthError {
        message
      }
    }
  }
  """

  static let TestWebhookEndpoint = """
  # Send a signed webhook.test event to an endpoint and return the attempt
  mutation TestWebhookEndpoint($id: ID!) {
    testWebhookEndpoint(id: $id) {
      __typename
      ... on WebhookTestResult {
        delivery {
          ...WebhookDeliveryFields
        }
        attempt {
          ...WebhookDeliveryAttemptFields
        }
      }
      ... on NotFoundError {
        ...NotFoundErrorFields
      }
      ... on RateLimitError {
        ...RateLimitErrorFields
      }
      ... on AuthError {
        ...AuthErrorFields
      }
    }
  }
  """

  static let UnlinkWallet = """
  mutation UnlinkWallet($walletId: ID!) {
    unlinkWallet(walletId: $walletId) {
      ... on DeleteSuccess {
        success
        deletedId
      }
      ... on NotFoundError {
        message
      }
      ... on AuthError {
        message
        code
      }
    }
  }
  """

  static let UnsubscribeFromCluster = """
  # Unsubscribe from real-time cluster updates
  mutation UnsubscribeFromCluster($clusterId: ID!) {
    unsubscribeFromCluster(clusterId: $clusterId)
  }
  """

  static let UpdateBillingDetails = """
  mutation UpdateBillingDetails($input: UpdateBillingDetailsInput!) {
    updateBillingDetails(input: $input) {
      customerType
      email
      name
      company
      vatNumber
      address {
        street
        city
        state
        postalCode
        country
      }
      isComplete
      updatedAt
      presentmentCurrency
    }
  }
  """

  static let UpdateMediaRetention = """
  # Apply a per-asset retention override on a finalized DVR / clip / VOD asset.
  # Set targetType to DVR | CLIP | VOD; either retentionDays (relative to NOW)
  # or retentionUntil must be set.
  mutation UpdateMediaRetention($input: UpdateMediaRetentionInput!) {
    updateMediaRetention(input: $input) {
      ... on EffectiveRetention {
        retentionDays
        retentionUntil
        source
      }
      ... on ValidationError {
        message
        field
      }
      ... on NotFoundError {
        message
      }
      ... on AuthError {
        message
      }
    }
  }
  """

  static let UpdatePushTarget = """
  # Update a multistream push target
  mutation UpdatePushTarget($id: ID!, $input: UpdatePushTargetInput!) {
    updatePushTarget(id: $id, input: $input) {
      ...PushTargetFields
    }
  }
  """

  static let UpdateSkipperConversation = """
  mutation UpdateSkipperConversation($id: ID!, $title: String!) {
    updateSkipperConversation(id: $id, title: $title) {
      id
      title
      updatedAt
    }
  }
  """

  static let UpdateStream = """
  # Update stream settings and configuration
  mutation UpdateStream($id: ID!, $input: UpdateStreamInput!) {
    updateStream(id: $id, input: $input) {
      __typename
      ... on Stream {
        ...StreamCoreFields
        metrics {
          ...StreamMetricsFields
        }
      }
      ... on ValidationError {
        ...ValidationErrorFields
      }
      ... on NotFoundError {
        ...NotFoundErrorFields
      }
      ... on AuthError {
        ...AuthErrorFields
      }
    }
  }
  """

  static let UpdateWebhookEndpoint = """
  # Change a webhook endpoint's URL, description, or event types
  mutation UpdateWebhookEndpoint($id: ID!, $input: UpdateWebhookEndpointInput!) {
    updateWebhookEndpoint(id: $id, input: $input) {
      __typename
      ... on WebhookEndpoint {
        ...WebhookEndpointFields
      }
      ... on ValidationError {
        ...ValidationErrorFields
      }
      ... on NotFoundError {
        ...NotFoundErrorFields
      }
      ... on AuthError {
        ...AuthErrorFields
      }
    }
  }
  """

  static let WalletLogin = """
  mutation WalletLogin($input: WalletLoginInput!) {
    walletLogin(input: $input) {
      ... on WalletLoginPayload {
        token
        user {
          id
          email
          name
          role
        }
        expiresAt
        isNewAccount
      }
      ... on ValidationError {
        message
        field
      }
    }
  }
  """

  // MARK: - subscriptions

  static let ConnectionEventsLive = """
  # Real-time viewer connection/disconnection events
  # Shows geographic distribution and session metrics for live streams
  subscription ConnectionEventsLive($streamId: ID) {
    liveConnectionEvents(streamId: $streamId) {
      eventId
      timestamp
      streamId
      sessionId
      connector
      nodeId
      countryCode
      city
      latitude
      longitude
      eventType
      sessionDurationSeconds
      bytesTransferred
    }
  }
  """

  static let IncidentUpdates = """
  # Changes to incidents the current user can see: the tenant's, or every incident for platform operators
  subscription IncidentUpdates {
    liveIncidentUpdates {
      incidentId
      clusterId
      status
      severity
      title
      change
      updatedAt
    }
  }
  """

  static let LiveConversationUpdates = """
  subscription LiveConversationUpdates($conversationId: ID) {
    liveConversationUpdates(conversationId: $conversationId) {
      id
      subject
      status
      updatedAt
      lastMessage {
        id
        conversationId
        sender
        createdAt
      }
    }
  }
  """

  static let LiveMessageReceived = """
  subscription LiveMessageReceived($conversationId: ID!) {
    liveMessageReceived(conversationId: $conversationId) {
      id
      conversationId
      sender
      createdAt
    }
  }
  """

  static let ProcessingEventsLive = """
  # Real-time transcoding/processing events
  # Tracks encode performance, renditions, and billing metrics
  subscription ProcessingEventsLive($streamId: ID) {
    liveProcessingEvents(streamId: $streamId) {
      timestamp
      nodeId
      streamId
      processType
      trackType
      durationMs
      inputCodec
      outputCodec
      segmentNumber
      width
      height
      renditionCount
      inputBytes
      outputBytesTotal
      turnaroundMs
      speedFactor
    }
  }
  """

  static let SkipperChat = """
  subscription SkipperChat($input: SkipperChatInput!) {
    skipperChat(input: $input) {
      ... on SkipperToken {
        __typename
        content
      }
      ... on SkipperToolStartEvent {
        __typename
        tool
      }
      ... on SkipperToolEndEvent {
        __typename
        tool
        error
      }
      ... on SkipperMeta {
        __typename
        confidence
        citations {
          label
          url
        }
        externalLinks {
          label
          url
        }
        details {
          title
          payload
        }
        blocks {
          content
          confidence
          sources {
            label
            url
          }
        }
      }
      ... on SkipperDone {
        __typename
        conversationId
        tokensInput
        tokensOutput
      }
    }
  }
  """

  static let StorageEventsLive = """
  # Real-time storage operations for clips/DVR
  # Tracks freeze + relay cache lifecycle and storage usage
  subscription StorageEventsLive($streamId: ID) {
    liveStorageEvents(streamId: $streamId) {
      timestamp
      streamId
      assetHash
      action
      assetType
      sizeBytes
      s3Url
      localPath
      nodeId
      durationMs
      warmDurationMs
      error
    }
  }
  """

  static let StreamEvents = """
  # Real-time stream lifecycle events including status changes and state transitions
  # Returns StreamSubscriptionEvent with rich proto payloads
  subscription StreamEvents($streamId: ID) {
    liveStreamEvents(streamId: $streamId) {
      eventId
      streamId
      nodeId
      type
      status
      timestamp
      details
      payload
      source
    }
  }
  """

  static let SystemHealth = """
  # System health and resource utilization updates for all infrastructure nodes
  # Monitors CPU, memory, disk usage, and node status across the platform
  subscription SystemHealth {
    liveSystemHealth {
      nodeId
      node
      location
      status
      cpuTenths
      isHealthy
      ramMax
      ramCurrent
      diskTotalBytes
      diskUsedBytes
      shmTotalBytes
      shmUsedBytes
      timestamp
    }
  }
  """

  static let TenantEvents = """
  # Public tenant events, the same messages webhooks deliver. Filter with types
  # (e.g. ["clip.ready", "clip.failed"]) and streamId; data carries the payload of
  # the event's type. The reason fields of the account, custom domain, and
  # payment events are aliased: their enum types differ from the media reason.
  subscription TenantEvents($types: [String!], $streamId: ID) {
    tenantEvents(types: $types, streamId: $streamId) {
      id
      type
      time
      subject
      data {
        __typename
        ... on StreamCreated {
          streamId
          name
          playbackId
        }
        ... on StreamUpdated {
          streamId
          changedFields
        }
        ... on StreamDeleted {
          streamId
        }
        ... on StreamKeyRotated {
          streamId
        }
        ... on StreamEnded {
          streamId
          playbackId
          sessionId
        }
        ... on StreamIngestDisconnected {
          streamId
          sessionId
          disconnectReason: reason
        }
        ... on RecordingChapterReady {
          artifact {
            ...EventArtifactFields
          }
          chapterId
          startMs
          endMs
          sizeBytes
        }
        ... on StreamConnected {
          streamId
          protocol
          sessionId
        }
        ... on StreamLive {
          streamId
          sessionId
        }
        ... on StreamIdle {
          streamId
          sessionId
        }
        ... on ClipRequested {
          artifact {
            ...EventArtifactFields
          }
          durationMs
        }
        ... on ClipReady {
          artifact {
            ...EventArtifactFields
          }
          durationMs
          sizeBytes
        }
        ... on ClipFailed {
          artifact {
            ...EventArtifactFields
          }
          reason
        }
        ... on RecordingReady {
          artifact {
            ...EventArtifactFields
          }
          durationMs
          sizeBytes
        }
        ... on RecordingFailed {
          artifact {
            ...EventArtifactFields
          }
          reason
        }
        ... on RecordingChapterFailed {
          artifact {
            ...EventArtifactFields
          }
          chapterId
          startMs
          endMs
          reason
        }
        ... on RecordingRepaired {
          artifact {
            ...EventArtifactFields
          }
        }
        ... on UploadCreated {
          artifact {
            ...EventArtifactFields
          }
          filename
          expectedSizeBytes
        }
        ... on UploadCompleted {
          artifact {
            ...EventArtifactFields
          }
          sizeBytes
        }
        ... on UploadAborted {
          artifact {
            ...EventArtifactFields
          }
        }
        ... on UploadReady {
          artifact {
            ...EventArtifactFields
          }
          durationMs
          sizeBytes
        }
        ... on UploadFailed {
          artifact {
            ...EventArtifactFields
          }
          reason
        }
        ... on MultistreamStatusChanged {
          streamId
          targetId
          targetName
          status
          previousStatus
        }
        ... on ApiTokenCreated {
          tokenId
          name
          permissions
          expiresAt
        }
        ... on ApiTokenRevoked {
          tokenId
        }
        ... on AccountSuspended {
          suspensionReason: reason
        }
        ... on CustomDomainVerified {
          domain
        }
        ... on CustomDomainFailed {
          domain
          domainFailureReason: reason
        }
        ... on InvoiceCreated {
          invoiceId
          amountDue {
            amountMinor
            currency
          }
          periodStart
          periodEnd
          dueAt
        }
        ... on InvoicePaid {
          invoiceId
          amountPaid {
            amountMinor
            currency
          }
        }
        ... on PaymentFailed {
          paymentId
          invoiceId
          amount {
            amountMinor
            currency
          }
          paymentFailureReason: reason
          provider
          providerReferenceId
        }
        ... on TopupCredited {
          topupId
          amount {
            amountMinor
            currency
          }
        }
        ... on BillingDetailsUpdated {
          changedFields
        }
      }
    }
  }
  """

  static let TrackListUpdates = """
  # Live updates to stream media tracks and encoding parameters
  # Includes video/audio codec details, bitrates, resolution, and quality tier changes
  subscription TrackListUpdates($streamId: ID!) {
    liveTrackListUpdates(streamId: $streamId) {
      streamId
      totalTracks
      videoTrackCount
      audioTrackCount
      qualityTier
      primaryWidth
      primaryHeight
      primaryFps
      primaryVideoBitrate
      primaryVideoCodec
      tracks {
        trackName
        trackType
        codec
        bitrateKbps
        bitrateBps
        buffer
        jitter
        width
        height
        fps
        resolution
        hasBFrames
        channels
        sampleRate
      }
    }
  }
  """

  static let ViewerMetricsStream = """
  # Live viewer connection and playback quality metrics
  # Includes bandwidth, packet loss, geographic location, and connection statistics
  subscription ViewerMetricsStream($streamId: ID!) {
    liveViewerMetrics(streamId: $streamId) {
      nodeId
      streamId
      action
      protocol
      host
      sessionId
      connectionTime
      position
      bandwidthInBps
      bandwidthOutBps
      bytesDownloaded
      bytesUploaded
      packetsSent
      packetsLost
      packetsRetransmitted
      # GeoIP enriched fields
      clientCity
      clientCountry
      clientLatitude
      clientLongitude
    }
  }
  """
}
