package catalog

import (
	"cmp"
	"sort"

	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/core/models"
)

type validationError struct {
	field string
	rule  string
}

func (err validationError) Error() string {
	return err.field + ": " + err.rule
}

func invalid(field, rule string) error {
	return validationError{field: field, rule: rule}
}

type Owner struct {
	providerID  accounts.ProviderID
	accountID   accounts.AccountID
	accountKind accounts.AccountKind
	scopeKey    accounts.ScopeKey
}

func NewOwner(providerID accounts.ProviderID, accountID accounts.AccountID, accountKind accounts.AccountKind, scopeKey accounts.ScopeKey) (Owner, error) {
	owner := Owner{
		providerID:  providerID,
		accountID:   accountID,
		accountKind: accountKind,
		scopeKey:    scopeKey,
	}
	if err := owner.Validate(); err != nil {
		return Owner{}, err
	}
	return owner, nil
}

func (owner Owner) ProviderID() accounts.ProviderID   { return owner.providerID }
func (owner Owner) AccountID() accounts.AccountID     { return owner.accountID }
func (owner Owner) AccountKind() accounts.AccountKind { return owner.accountKind }
func (owner Owner) ScopeKey() accounts.ScopeKey       { return owner.scopeKey }

func (owner Owner) Validate() error {
	if err := owner.providerID.Validate(); err != nil {
		return invalid("owner.provider_id", err.Error())
	}
	if err := owner.accountID.Validate(); err != nil {
		return invalid("owner.account_id", err.Error())
	}
	if err := owner.accountKind.Validate(); err != nil {
		return invalid("owner.account_kind", err.Error())
	}
	if err := owner.scopeKey.Validate(); err != nil {
		return invalid("owner.scope_key", err.Error())
	}
	return nil
}

func (owner Owner) key() string {
	return owner.providerID.String() + "\x00" + owner.accountID.String() + "\x00" + owner.accountKind.String() + "\x00" + owner.scopeKey.String()
}

func (owner Owner) Key() string {
	return owner.key()
}

func (owner Owner) equal(other Owner) bool {
	return owner.providerID == other.providerID &&
		owner.accountID == other.accountID &&
		owner.accountKind == other.accountKind &&
		owner.scopeKey == other.scopeKey
}

func (owner Owner) Equal(other Owner) bool {
	return owner.equal(other)
}

func compareOwners(left, right Owner) int {
	if c := cmp.Compare(left.providerID.String(), right.providerID.String()); c != 0 {
		return c
	}
	if c := cmp.Compare(left.accountID.String(), right.accountID.String()); c != 0 {
		return c
	}
	if c := cmp.Compare(left.accountKind.String(), right.accountKind.String()); c != 0 {
		return c
	}
	return cmp.Compare(left.scopeKey.String(), right.scopeKey.String())
}

type Snapshot struct {
	owner                Owner
	credentialGeneration accounts.Generation
	fetchedAt            accounts.Timestamp
	freshness            models.Freshness
	variants             models.ServingVariants
}

func NewSnapshot(
	owner Owner,
	credentialGeneration accounts.Generation,
	fetchedAt accounts.Timestamp,
	freshness models.Freshness,
	variants models.ServingVariants,
) (Snapshot, error) {
	snapshot := Snapshot{
		owner:                owner,
		credentialGeneration: credentialGeneration,
		fetchedAt:            fetchedAt,
		freshness:            freshness,
		variants:             variants,
	}
	if err := snapshot.Validate(); err != nil {
		return Snapshot{}, err
	}
	return snapshot, nil
}

func (snapshot Snapshot) Owner() Owner { return snapshot.owner }
func (snapshot Snapshot) CredentialGeneration() accounts.Generation {
	return snapshot.credentialGeneration
}
func (snapshot Snapshot) FetchedAt() accounts.Timestamp    { return snapshot.fetchedAt }
func (snapshot Snapshot) Freshness() models.Freshness      { return snapshot.freshness }
func (snapshot Snapshot) Variants() models.ServingVariants { return snapshot.variants }

func (snapshot Snapshot) Validate() error {
	if err := snapshot.owner.Validate(); err != nil {
		return invalid("snapshot.owner", err.Error())
	}
	if err := snapshot.credentialGeneration.Validate(); err != nil {
		return invalid("snapshot.credential_generation", err.Error())
	}
	if err := snapshot.fetchedAt.Validate(); err != nil {
		return invalid("snapshot.fetched_at", err.Error())
	}
	if err := snapshot.freshness.Validate(); err != nil {
		return invalid("snapshot.freshness", err.Error())
	}
	if err := snapshot.variants.Validate(); err != nil {
		return invalid("snapshot.variants", err.Error())
	}
	for _, v := range snapshot.variants.Values() {
		if v.Freshness() != snapshot.freshness {
			return invalid("snapshot.variants", "variant freshness does not match snapshot freshness")
		}
	}
	return nil
}

type Catalog struct {
	snapshots map[string]Snapshot
}

func NewCatalog() *Catalog {
	return &Catalog{
		snapshots: make(map[string]Snapshot),
	}
}

func (c *Catalog) Put(snapshot Snapshot) error {
	if err := snapshot.Validate(); err != nil {
		return err
	}
	c.snapshots[snapshot.owner.key()] = snapshot
	return nil
}

func (c *Catalog) Get(owner Owner) (Snapshot, bool, error) {
	if err := owner.Validate(); err != nil {
		return Snapshot{}, false, err
	}
	snapshot, ok := c.snapshots[owner.key()]
	if !ok {
		return Snapshot{}, false, nil
	}
	return snapshot, true, nil
}

func (c *Catalog) Remove(owner Owner) error {
	if err := owner.Validate(); err != nil {
		return err
	}
	delete(c.snapshots, owner.key())
	return nil
}

func (c *Catalog) MarkStale(owner Owner) error {
	if err := owner.Validate(); err != nil {
		return err
	}
	snapshot, ok := c.snapshots[owner.key()]
	if !ok {
		return nil
	}
	staleSnapshot, err := snapshot.markStale()
	if err != nil {
		return err
	}
	c.snapshots[owner.key()] = staleSnapshot
	return nil
}

func (c *Catalog) Snapshots() []Snapshot {
	result := make([]Snapshot, 0, len(c.snapshots))
	for _, snap := range c.snapshots {
		result = append(result, snap)
	}
	sort.Slice(result, func(left, right int) bool {
		return compareOwners(result[left].owner, result[right].owner) < 0
	})
	return result
}

func (c *Catalog) Len() int {
	return len(c.snapshots)
}

func (snapshot Snapshot) markStale() (Snapshot, error) {
	staleVariants, err := markStaleVariants(snapshot.variants)
	if err != nil {
		return Snapshot{}, err
	}
	return Snapshot{
		owner:                snapshot.owner,
		credentialGeneration: snapshot.credentialGeneration,
		fetchedAt:            snapshot.fetchedAt,
		freshness:            models.FreshnessStale,
		variants:             staleVariants,
	}, nil
}

func markStaleVariants(variants models.ServingVariants) (models.ServingVariants, error) {
	values := variants.Values()
	staleValues := make([]models.ServingVariant, len(values))
	for i, v := range values {
		staleV, err := withFreshness(v, models.FreshnessStale)
		if err != nil {
			return models.ServingVariants{}, err
		}
		staleValues[i] = staleV
	}
	return models.NewServingVariants(staleValues)
}

func withFreshness(v models.ServingVariant, freshness models.Freshness) (models.ServingVariant, error) {
	if v.Freshness() == freshness {
		return v, nil
	}
	return models.NewServingVariant(models.ServingVariantInput{
		HostModelID:              v.HostModelID(),
		ProviderModelID:          v.ProviderModelID(),
		UpstreamExecutionModelID: v.UpstreamExecutionModelID(),
		FamilyID:                 v.FamilyID(),
		DisplayName:              v.DisplayName(),
		Capabilities:             v.Capabilities(),
		ContextTokenLimit:        v.ContextTokenLimit(),
		OutputTokenLimit:         v.OutputTokenLimit(),
		Freshness:                freshness,
	})
}

type MergedVariant struct {
	variant models.ServingVariant
	owners  []Owner
}

type MergeResult struct {
	variants        []MergedVariant
	omittedVariants uint64
}

func (result MergeResult) Variants() []MergedVariant {
	if len(result.variants) == 0 {
		return []MergedVariant{}
	}
	return append([]MergedVariant(nil), result.variants...)
}

func (result MergeResult) OmittedVariants() uint64 {
	return result.omittedVariants
}

func newMergedVariant(variant models.ServingVariant, owners []Owner) (MergedVariant, error) {
	clonedOwners := cloneOwners(owners)
	sort.Slice(clonedOwners, func(left, right int) bool {
		return compareOwners(clonedOwners[left], clonedOwners[right]) < 0
	})
	mv := MergedVariant{
		variant: variant,
		owners:  clonedOwners,
	}
	if err := mv.Validate(); err != nil {
		return MergedVariant{}, err
	}
	return mv, nil
}

func (mv MergedVariant) Variant() models.ServingVariant { return mv.variant }
func (mv MergedVariant) Owners() []Owner                { return cloneOwners(mv.owners) }

func (mv MergedVariant) Validate() error {
	if err := mv.variant.Validate(); err != nil {
		return invalid("merged_variant.variant", err.Error())
	}
	if len(mv.owners) == 0 {
		return invalid("merged_variant.owners", "must not be empty")
	}
	for i, owner := range mv.owners {
		if err := owner.Validate(); err != nil {
			return invalid("merged_variant.owners", err.Error())
		}
		if i > 0 && compareOwners(mv.owners[i-1], owner) >= 0 {
			return invalid("merged_variant.owners", "must be sorted and unique")
		}
	}
	return nil
}

func cloneOwners(owners []Owner) []Owner {
	if owners == nil {
		return nil
	}
	result := make([]Owner, len(owners))
	copy(result, owners)
	return result
}

type mergeVariantContributor struct {
	variant        models.ServingVariant
	owner          Owner
	fetchedAt      accounts.Timestamp
	fetchedAtValid bool
}

func MergeSnapshots(snapshots []Snapshot) (MergeResult, error) {
	if len(snapshots) == 0 {
		return MergeResult{variants: []MergedVariant{}}, nil
	}

	seenOwners := make(map[string]struct{}, len(snapshots))
	for _, snap := range snapshots {
		if err := validateSnapshotMergeFacts(snap); err != nil {
			return MergeResult{}, invalid("merge_snapshots", err.Error())
		}
		k := snap.Owner().key()
		if _, exists := seenOwners[k]; exists {
			return MergeResult{}, invalid("merge_snapshots", "duplicate owner across input snapshots")
		}
		seenOwners[k] = struct{}{}
	}

	firstProvider := snapshots[0].Owner().ProviderID()
	for _, snap := range snapshots[1:] {
		if snap.Owner().ProviderID() != firstProvider {
			return MergeResult{}, invalid("merge_snapshots", "mixed provider_id across snapshots")
		}
	}

	type group struct {
		providerModelID models.ProviderModelID
		items           []mergeVariantContributor
	}

	groupsMap := make(map[string]*group)
	var groupKeys []string

	for _, snap := range snapshots {
		for _, variant := range snap.Variants().Values() {
			pID := variant.ProviderModelID().String()
			g, exists := groupsMap[pID]
			if !exists {
				g = &group{
					providerModelID: variant.ProviderModelID(),
				}
				groupsMap[pID] = g
				groupKeys = append(groupKeys, pID)
			}
			g.items = append(g.items, mergeVariantContributor{
				variant:        variant,
				owner:          snap.Owner(),
				fetchedAt:      snap.FetchedAt(),
				fetchedAtValid: snap.FetchedAt().Validate() == nil,
			})
		}
	}

	result := make([]MergedVariant, 0, len(groupsMap))
	var omittedVariants uint64

	for _, pID := range groupKeys {
		g := groupsMap[pID]
		first := g.items[0].variant

		resolvedHostModelID, hostOK := resolveRequiredMergeField(
			g.items,
			func(variant models.ServingVariant) models.HostModelID {
				return variant.HostModelID()
			},
		)
		resolvedUpstreamExecutionModelID, upstreamOK := resolveRequiredMergeField(
			g.items,
			func(variant models.ServingVariant) models.UpstreamExecutionModelID {
				return variant.UpstreamExecutionModelID()
			},
		)
		resolvedFamilyID, familyOK := resolveRequiredMergeField(
			g.items,
			func(variant models.ServingVariant) models.FamilyID {
				return variant.FamilyID()
			},
		)
		resolvedDisplayName, displayOK := resolveOptionalMergeField(
			g.items,
			models.AbsentDisplayName(),
			func(variant models.ServingVariant) (models.DisplayName, bool) {
				value := variant.DisplayName()
				_, present := value.Value()
				return value, present
			},
		)
		resolvedContextTokenLimit, contextOK := resolveOptionalMergeField(
			g.items,
			models.AbsentTokenLimit(),
			func(variant models.ServingVariant) (models.TokenLimit, bool) {
				value := variant.ContextTokenLimit()
				_, present := value.Value()
				return value, present
			},
		)
		resolvedOutputTokenLimit, outputOK := resolveOptionalMergeField(
			g.items,
			models.AbsentTokenLimit(),
			func(variant models.ServingVariant) (models.TokenLimit, bool) {
				value := variant.OutputTokenLimit()
				_, present := value.Value()
				return value, present
			},
		)
		if !hostOK || !upstreamOK || !familyOK || !displayOK ||
			!contextOK || !outputOK {
			omittedVariants++
			continue
		}

		capMap := make(map[models.Capability]bool)
		for _, item := range g.items {
			for _, c := range item.variant.Capabilities() {
				capMap[c] = true
			}
		}
		mergedCaps := make([]models.Capability, 0, len(capMap))
		for c := range capMap {
			mergedCaps = append(mergedCaps, c)
		}
		sort.Slice(mergedCaps, func(i, j int) bool {
			return mergedCaps[i] < mergedCaps[j]
		})

		mergedFreshness := models.FreshnessFresh
		for _, item := range g.items {
			if item.variant.Freshness() == models.FreshnessStale {
				mergedFreshness = models.FreshnessStale
				break
			}
		}

		mergedServingVariant, err := models.NewServingVariant(models.ServingVariantInput{
			HostModelID:              resolvedHostModelID,
			ProviderModelID:          first.ProviderModelID(),
			UpstreamExecutionModelID: resolvedUpstreamExecutionModelID,
			FamilyID:                 resolvedFamilyID,
			DisplayName:              resolvedDisplayName,
			Capabilities:             mergedCaps,
			ContextTokenLimit:        resolvedContextTokenLimit,
			OutputTokenLimit:         resolvedOutputTokenLimit,
			Freshness:                mergedFreshness,
		})
		if err != nil {
			return MergeResult{}, invalid("merge_snapshots", err.Error())
		}

		ownerMap := make(map[string]Owner)
		var owners []Owner
		for _, item := range g.items {
			k := item.owner.key()
			if _, exists := ownerMap[k]; !exists {
				ownerMap[k] = item.owner
				owners = append(owners, item.owner)
			}
		}

		mergedVar, err := newMergedVariant(mergedServingVariant, owners)
		if err != nil {
			return MergeResult{}, invalid("merge_snapshots", err.Error())
		}
		result = append(result, mergedVar)
	}

	sort.Slice(result, func(i, j int) bool {
		return compareMergedVariants(result[i], result[j]) < 0
	})

	return MergeResult{
		variants:        result,
		omittedVariants: omittedVariants,
	}, nil
}

func validateSnapshotMergeFacts(snapshot Snapshot) error {
	if err := snapshot.owner.Validate(); err != nil {
		return invalid("snapshot.owner", err.Error())
	}
	if err := snapshot.credentialGeneration.Validate(); err != nil {
		return invalid("snapshot.credential_generation", err.Error())
	}
	if err := snapshot.freshness.Validate(); err != nil {
		return invalid("snapshot.freshness", err.Error())
	}
	if err := snapshot.variants.Validate(); err != nil {
		return invalid("snapshot.variants", err.Error())
	}
	for _, variant := range snapshot.variants.Values() {
		if variant.Freshness() != snapshot.freshness {
			return invalid("snapshot.variants", "variant freshness does not match snapshot freshness")
		}
	}
	return nil
}

func resolveRequiredMergeField[T comparable](
	contributors []mergeVariantContributor,
	value func(models.ServingVariant) T,
) (T, bool) {
	resolved := value(contributors[0].variant)
	conflict := false
	for _, contributor := range contributors[1:] {
		if value(contributor.variant) != resolved {
			conflict = true
			break
		}
	}
	if !conflict {
		return resolved, true
	}
	authority, ok := uniqueNewestContributor(contributors)
	if !ok {
		var zero T
		return zero, false
	}
	return value(authority.variant), true
}

func resolveOptionalMergeField[T comparable](
	contributors []mergeVariantContributor,
	absent T,
	value func(models.ServingVariant) (T, bool),
) (T, bool) {
	claimants := make([]mergeVariantContributor, 0, len(contributors))
	for _, contributor := range contributors {
		if _, present := value(contributor.variant); present {
			claimants = append(claimants, contributor)
		}
	}
	if len(claimants) == 0 {
		return absent, true
	}
	resolved, _ := value(claimants[0].variant)
	conflict := false
	for _, claimant := range claimants[1:] {
		candidate, _ := value(claimant.variant)
		if candidate != resolved {
			conflict = true
			break
		}
	}
	if !conflict {
		return resolved, true
	}
	authority, ok := uniqueNewestContributor(claimants)
	if !ok {
		return absent, false
	}
	resolved, _ = value(authority.variant)
	return resolved, true
}

func uniqueNewestContributor(
	contributors []mergeVariantContributor,
) (mergeVariantContributor, bool) {
	var newest mergeVariantContributor
	found := false
	unique := false
	for _, contributor := range contributors {
		if !contributor.fetchedAtValid {
			return mergeVariantContributor{}, false
		}
		if !found || contributor.fetchedAt.Time().After(newest.fetchedAt.Time()) {
			newest = contributor
			found = true
			unique = true
			continue
		}
		if contributor.fetchedAt.Time().Equal(newest.fetchedAt.Time()) {
			unique = false
		}
	}
	return newest, found && unique
}

func compareMergedVariants(left, right MergedVariant) int {
	vLeft, vRight := left.Variant(), right.Variant()
	if c := cmp.Compare(vLeft.HostModelID().String(), vRight.HostModelID().String()); c != 0 {
		return c
	}
	if c := cmp.Compare(vLeft.ProviderModelID().String(), vRight.ProviderModelID().String()); c != 0 {
		return c
	}
	return cmp.Compare(vLeft.UpstreamExecutionModelID().String(), vRight.UpstreamExecutionModelID().String())
}
