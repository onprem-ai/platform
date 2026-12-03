<template>
  <div class="space-y-6">
    <!-- Header on one line: the title with the profile count on the left, the search,
         the filters and the menu on the right. On a narrow window the controls wrap
         below the title. -->
    <div class="flex flex-wrap items-center justify-between gap-x-4 gap-y-3">
      <!-- The title and the profile count. -->
      <div class="flex items-center gap-2">
        <Box class="h-[22px] w-[22px] text-muted-foreground" />
        <div class="flex items-baseline gap-2">
          <h1 class="whitespace-nowrap text-2xl font-semibold">Model Catalog</h1>
          <span class="whitespace-nowrap text-sm text-muted-foreground" data-testid="models-profile-count">
            <Loader2 v-if="loading && configs.length === 0" class="h-3.5 w-3.5 animate-spin" aria-label="Loading" />
            <template v-else>({{ filteredConfigs.length }} profiles)</template>
          </span>
        </div>
      </div>
      <!-- The search and the filters, with the menu at the end, right-aligned. -->
      <div class="ml-auto flex flex-wrap items-center justify-end gap-2">
        <!-- Search input -->
        <div class="relative">
          <!-- Above the input: in the dark theme the input's backdrop blur paints it
               over earlier elements, so the icon needs its own layer. -->
          <Search class="pointer-events-none absolute left-2 top-1/2 z-10 h-3.5 w-3.5 -translate-y-1/2 text-muted-foreground" aria-hidden="true" />
          <input
            v-model="searchQuery"
            type="text"
            placeholder="Search models..."
            class="h-8 w-48 rounded-md border border-input bg-card shadow-card pl-7 pr-2 text-xs dark:bg-background/40 dark:backdrop-blur-sm placeholder:text-muted-foreground focus:outline-none focus:ring-1 focus:ring-ring"
          />
        </div>

        <!-- The filters as one joined group of icon buttons. Each one's name and its
             selection are in the button's tooltip and accessible name, and in the header
             of its menu. The user asked for the dot: it appears only while a filter
             differs from its default. -->
        <div class="control-group" role="group" aria-label="Filters" data-testid="models-filters">
          <!-- Modality multiselect dropdown -->
          <DropdownMenu>
            <DropdownMenuTrigger as-child>
              <button
                :class="FILTER_TRIGGER_CLASS"
                :title="`Modality: ${selectedModalityLabel}`"
                :aria-label="`Modality: ${selectedModalityLabel}`"
                data-testid="models-filter-modality"
              >
                <Shapes class="h-4 w-4" />
                <span v-if="modalityFilterChanged" :class="FILTER_CHANGED_DOT_CLASS" data-testid="models-filter-modality-changed" />
              </button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end" class="min-w-[150px]">
              <DropdownMenuLabel class="text-xs">Modality</DropdownMenuLabel>
              <DropdownMenuSeparator />
              <DropdownMenuItem
                v-for="(modalityLabel, modality) in MODALITY_LABELS"
                :key="modality"
                class="text-xs cursor-pointer"
                :data-testid="`models-filter-modality-${modality}`"
                @select.prevent="toggleModality(modality)"
              >
                <Check v-if="selectedModalities.has(modality)" class="h-3.5 w-3.5 mr-2" />
                <span v-else class="h-3.5 w-3.5 mr-2 inline-block" />
                {{ modalityLabel }}
              </DropdownMenuItem>
              <FilterResetMenuItem :at-default="!modalityFilterChanged" test-id="models-filter-modality-reset" @reset="resetModalityFilter" />
            </DropdownMenuContent>
          </DropdownMenu>

          <!-- Maturity dropdown -->
          <DropdownMenu>
            <DropdownMenuTrigger as-child>
              <button
                :class="FILTER_TRIGGER_CLASS"
                :title="`Maturity: ${selectedMaturityLabel}`"
                :aria-label="`Maturity: ${selectedMaturityLabel}`"
                data-testid="models-filter-maturity"
              >
                <BadgeCheck class="h-4 w-4" />
                <span v-if="maturityFilterChanged" :class="FILTER_CHANGED_DOT_CLASS" data-testid="models-filter-maturity-changed" />
              </button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end" class="min-w-[140px]">
              <DropdownMenuLabel class="text-xs">Maturity</DropdownMenuLabel>
              <DropdownMenuSeparator />
              <DropdownMenuItem class="text-xs cursor-pointer" @click="selectedMaturity = ''">
                <Circle class="h-4 w-4 mr-2" />
                All
                <Check v-if="selectedMaturity === ''" class="h-3.5 w-3.5 ml-auto" />
              </DropdownMenuItem>
              <DropdownMenuItem class="text-xs cursor-pointer" @click="selectedMaturity = 'stable'">
                <CheckCircle class="h-4 w-4 mr-2" />
                Stable
                <Check v-if="selectedMaturity === 'stable'" class="h-3.5 w-3.5 ml-auto" />
              </DropdownMenuItem>
              <DropdownMenuItem class="text-xs cursor-pointer" @click="selectedMaturity = 'experimental'">
                <FlaskConical class="h-4 w-4 mr-2" />
                Experimental
                <Check v-if="selectedMaturity === 'experimental'" class="h-3.5 w-3.5 ml-auto" />
              </DropdownMenuItem>
              <DropdownMenuItem class="text-xs cursor-pointer" @click="selectedMaturity = 'unsupported'">
                <AlertTriangle class="h-4 w-4 mr-2" />
                Unsupported
                <Check v-if="selectedMaturity === 'unsupported'" class="h-3.5 w-3.5 ml-auto" />
              </DropdownMenuItem>
              <DropdownMenuItem class="text-xs cursor-pointer" @click="selectedMaturity = 'deprecated'">
                <Archive class="h-4 w-4 mr-2" />
                Deprecated
                <Check v-if="selectedMaturity === 'deprecated'" class="h-3.5 w-3.5 ml-auto" />
              </DropdownMenuItem>
              <FilterResetMenuItem :at-default="!maturityFilterChanged" test-id="models-filter-maturity-reset" @reset="resetMaturityFilter" />
            </DropdownMenuContent>
          </DropdownMenu>

          <!-- GPU count multiselect: preselected with the GPU counts one registered
               inference node has enough GPUs for (the control plane's filter options). -->
          <DropdownMenu>
            <DropdownMenuTrigger as-child>
              <button
                :class="FILTER_TRIGGER_CLASS"
                :title="filterOptions === null ? 'GPUs: loading' : `GPUs: ${selectedGpuLabel}`"
                :aria-label="filterOptions === null ? 'GPUs: loading' : `GPUs: ${selectedGpuLabel}`"
                data-testid="models-filter-gpus"
              >
                <Loader2 v-if="filterOptions === null" class="h-4 w-4 animate-spin" aria-hidden="true" />
                <Cpu v-else class="h-4 w-4" />
                <span v-if="gpuFilterChanged" :class="FILTER_CHANGED_DOT_CLASS" data-testid="models-filter-gpus-changed" />
              </button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end" class="min-w-[120px]">
              <DropdownMenuLabel class="text-xs">GPUs</DropdownMenuLabel>
              <DropdownMenuSeparator />
              <DropdownMenuItem v-if="filterOptions === null" class="text-xs" disabled>
                <Loader2 class="h-3.5 w-3.5 mr-2 animate-spin" aria-label="Loading" />
              </DropdownMenuItem>
              <DropdownMenuItem
                v-else-if="filterOptions.gpu_counts.length === 0"
                class="text-xs"
                disabled
              >
                No profile is listed
              </DropdownMenuItem>
              <DropdownMenuItem
                v-for="gpuCount in filterOptions?.gpu_counts ?? []"
                :key="gpuCount"
                class="text-xs cursor-pointer"
                :data-testid="`models-filter-gpus-${gpuCount}`"
                @select.prevent="toggleGpuCount(gpuCount)"
              >
                <Check v-if="selectedGpuCounts?.has(gpuCount)" class="h-3.5 w-3.5 mr-2" />
                <span v-else class="h-3.5 w-3.5 mr-2 inline-block" />
                {{ gpuCountLabel(gpuCount) }}
              </DropdownMenuItem>
              <FilterResetMenuItem :at-default="!gpuFilterChanged" test-id="models-filter-gpus-reset" @reset="resetGpuFilter" />
            </DropdownMenuContent>
          </DropdownMenu>

          <!-- Hardware multiselect: the hardware products the listed profiles are tested on
               (hardware.gpu.product in ai-deploy.yaml), preselected with the ones a
               registered inference node has. -->
          <DropdownMenu>
            <DropdownMenuTrigger as-child>
              <button
                :class="FILTER_TRIGGER_CLASS"
                :title="filterOptions === null ? 'Hardware: loading' : `Hardware: ${selectedHardwareLabel}`"
                :aria-label="filterOptions === null ? 'Hardware: loading' : `Hardware: ${selectedHardwareLabel}`"
                data-testid="models-filter-hardware"
              >
                <Loader2 v-if="filterOptions === null" class="h-4 w-4 animate-spin" aria-hidden="true" />
                <CircuitBoard v-else class="h-4 w-4" />
                <span v-if="hardwareFilterChanged" :class="FILTER_CHANGED_DOT_CLASS" data-testid="models-filter-hardware-changed" />
              </button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end" class="min-w-[200px]">
              <DropdownMenuLabel class="text-xs">Hardware</DropdownMenuLabel>
              <DropdownMenuSeparator />
              <DropdownMenuItem v-if="filterOptions === null" class="text-xs" disabled>
                <Loader2 class="h-3.5 w-3.5 mr-2 animate-spin" aria-label="Loading" />
              </DropdownMenuItem>
              <DropdownMenuItem
                v-else-if="filterOptions.hardware_products.length === 0"
                class="text-xs"
                disabled
              >
                No profile names a hardware product
              </DropdownMenuItem>
              <DropdownMenuItem
                v-for="hardwareProduct in filterOptions?.hardware_products ?? []"
                :key="hardwareProduct.hardware_product_id"
                class="text-xs cursor-pointer"
                :data-testid="`models-filter-hardware-${hardwareProduct.hardware_product_id}`"
                @select.prevent="toggleHardwareProduct(hardwareProduct.hardware_product_id)"
              >
                <Check v-if="selectedHardwareProductIds?.has(hardwareProduct.hardware_product_id)" class="h-3.5 w-3.5 mr-2" />
                <span v-else class="h-3.5 w-3.5 mr-2 inline-block" />
                {{ hardwareProduct.display_name ?? hardwareProduct.hardware_product_id }}
              </DropdownMenuItem>
              <FilterResetMenuItem :at-default="!hardwareFilterChanged" test-id="models-filter-hardware-reset" @reset="resetHardwareFilter" />
            </DropdownMenuContent>
          </DropdownMenu>

          <!-- Source license dropdown -->
          <DropdownMenu>
            <DropdownMenuTrigger as-child>
              <button
                :class="FILTER_TRIGGER_CLASS"
                :title="`License: ${selectedLicense || 'any'}`"
                :aria-label="`License: ${selectedLicense || 'any'}`"
                data-testid="models-filter-license"
              >
                <Scale class="h-4 w-4" />
                <span v-if="licenseFilterChanged" :class="FILTER_CHANGED_DOT_CLASS" data-testid="models-filter-license-changed" />
              </button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end" class="min-w-[120px]">
              <DropdownMenuLabel class="text-xs">License</DropdownMenuLabel>
              <DropdownMenuSeparator />
              <DropdownMenuItem class="text-xs cursor-pointer" @click="selectedLicense = ''">
                <Check v-if="selectedLicense === ''" class="h-3.5 w-3.5 mr-2" />
                <span v-else class="h-3.5 w-3.5 mr-2 inline-block" />
                Any
              </DropdownMenuItem>
              <DropdownMenuItem
                v-for="licenseOption in availableLicenseOptions"
                :key="licenseOption"
                class="text-xs cursor-pointer"
                @click="selectedLicense = licenseOption"
              >
                <Check v-if="selectedLicense === licenseOption" class="h-3.5 w-3.5 mr-2" />
                <span v-else class="h-3.5 w-3.5 mr-2 inline-block" />
                {{ licenseOption }}
              </DropdownMenuItem>
              <FilterResetMenuItem :at-default="!licenseFilterChanged" test-id="models-filter-license-reset" @reset="resetLicenseFilter" />
            </DropdownMenuContent>
          </DropdownMenu>

          <!-- Catalog multiselect: the enabled model catalogs, preselected with the
               official deployment catalog (github.com/onprem-ai/deployment-catalog), as the
               control plane's filter options name it. -->
          <DropdownMenu>
            <DropdownMenuTrigger as-child>
              <button
                :class="FILTER_TRIGGER_CLASS"
                :title="filterOptions === null ? 'Catalogs: loading' : `Catalogs: ${selectedCatalogLabel}`"
                :aria-label="filterOptions === null ? 'Catalogs: loading' : `Catalogs: ${selectedCatalogLabel}`"
                data-testid="models-filter-catalogs"
              >
                <Loader2 v-if="filterOptions === null" class="h-4 w-4 animate-spin" aria-hidden="true" />
                <Library v-else class="h-4 w-4" />
                <span v-if="catalogFilterChanged" :class="FILTER_CHANGED_DOT_CLASS" data-testid="models-filter-catalogs-changed" />
              </button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end" class="min-w-[200px]">
              <DropdownMenuLabel class="text-xs">Catalogs</DropdownMenuLabel>
              <DropdownMenuSeparator />
              <DropdownMenuItem v-if="filterOptions === null" class="text-xs" disabled>
                <Loader2 class="h-3.5 w-3.5 mr-2 animate-spin" aria-label="Loading" />
              </DropdownMenuItem>
              <DropdownMenuItem
                v-else-if="filterOptions.model_catalogs.length === 0"
                class="text-xs"
                disabled
              >
                No catalog is enabled
              </DropdownMenuItem>
              <DropdownMenuItem
                v-for="modelCatalog in filterOptions?.model_catalogs ?? []"
                :key="modelCatalog.model_catalog_id"
                class="text-xs cursor-pointer"
                :data-testid="`models-filter-catalogs-${modelCatalog.model_catalog_id}`"
                @select.prevent="toggleCatalog(modelCatalog.model_catalog_id)"
              >
                <Check v-if="selectedCatalogIds?.has(modelCatalog.model_catalog_id)" class="h-3.5 w-3.5 mr-2" />
                <span v-else class="h-3.5 w-3.5 mr-2 inline-block" />
                {{ catalogName(modelCatalog.model_catalog_id) }}
              </DropdownMenuItem>
              <FilterResetMenuItem :at-default="!catalogFilterChanged" test-id="models-filter-catalogs-reset" @reset="resetCatalogFilter" />
            </DropdownMenuContent>
          </DropdownMenu>
        </div>

        <DropdownMenu>
          <DropdownMenuTrigger as-child>
            <button
              class="control relative inline-flex items-center justify-center px-2 h-8"
              :title="catalogsWithUpdate.length > 0
                ? `More options: ${catalogsWithUpdate.length === 1 ? '1 model catalog has' : `${catalogsWithUpdate.length} model catalogs have`} an update`
                : 'More options'"
              data-testid="models-menu"
            >
              <Menu class="h-4 w-4" />
              <!-- The user asked for this mark: it appears only while a catalog has an
                   update to apply. -->
              <span
                v-if="catalogsWithUpdate.length > 0"
                class="absolute -right-0.5 -top-0.5 h-2 w-2 rounded-full bg-amber-500"
                data-testid="models-menu-update-indicator"
              />
            </button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="end" class="min-w-[160px]">
            <DropdownMenuSub>
              <DropdownMenuSubTrigger class="text-xs cursor-pointer">
                View
              </DropdownMenuSubTrigger>
              <DropdownMenuPortal>
                <DropdownMenuSubContent class="min-w-[120px]">
                  <DropdownMenuItem
                    class="text-xs cursor-pointer"
                    @click="viewMode = 'grid'"
                  >
                    <LayoutGrid v-if="viewMode === 'grid'" class="h-3.5 w-3.5 mr-2" />
                    <span v-else class="h-3.5 w-3.5 mr-2 inline-block" />
                    Grid
                  </DropdownMenuItem>
                  <DropdownMenuItem
                    class="text-xs cursor-pointer"
                    @click="viewMode = 'list'"
                  >
                    <List v-if="viewMode === 'list'" class="h-3.5 w-3.5 mr-2" />
                    <span v-else class="h-3.5 w-3.5 mr-2 inline-block" />
                    List
                  </DropdownMenuItem>
                </DropdownMenuSubContent>
              </DropdownMenuPortal>
            </DropdownMenuSub>

            <!-- Every filter back to its default at once. Always drawn; disabled, with the
                 reason, while no filter differs from its default. -->
            <DropdownMenuItem
              class="text-xs cursor-pointer"
              data-testid="models-menu-reset-filters"
              :disabled="!anyFilterChanged"
              @click="resetAllFilters"
            >
              <RotateCcw class="h-4 w-4 mr-2" />
              Reset all filters
              <DisabledReason :reason="anyFilterChanged ? null : 'Every filter is at its default.'" />
            </DropdownMenuItem>

            <DropdownMenuSeparator />
            <!-- Always drawn: a spinner while the check runs, disabled with the reason
                 when there is nothing to update or the account cannot. -->
            <DropdownMenuItem
              class="text-xs cursor-pointer"
              data-testid="models-menu-update-catalogs"
              :disabled="catalogUpdatesChecking || applyCatalogUpdatesUnavailableReason !== null"
              @click="applyCatalogUpdates"
            >
              <Loader2
                v-if="catalogUpdatesChecking || catalogUpdatesApplying"
                class="h-4 w-4 mr-2 animate-spin"
                data-testid="models-menu-update-catalogs-loading"
              />
              <Download v-else class="h-4 w-4 mr-2" />
              Update catalogs
              <Badge
                v-if="catalogsWithUpdate.length > 0"
                variant="outline"
                class="ml-auto border-amber-500 px-1.5 py-0 text-[10px] text-amber-700 dark:text-amber-400"
                data-testid="models-menu-update-catalogs-count"
              >
                {{ catalogsWithUpdate.length }}
              </Badge>
              <Tooltip v-else-if="!catalogUpdatesChecking && applyCatalogUpdatesUnavailableReason !== null">
                <TooltipTrigger as-child>
                  <span
                    class="pointer-events-auto ml-auto inline-flex cursor-help text-muted-foreground"
                    :aria-label="applyCatalogUpdatesUnavailableReason"
                    data-testid="models-menu-update-catalogs-reason"
                  >
                    <Info class="h-3.5 w-3.5" />
                  </span>
                </TooltipTrigger>
                <TooltipContent class="max-w-xs">
                  <span class="block">{{ applyCatalogUpdatesUnavailableReason }}</span>
                  <span
                    v-if="catalogUpdatesCheckedAgo !== null"
                    class="block opacity-80"
                    data-testid="models-menu-update-catalogs-checked-ago"
                  >{{ catalogUpdatesCheckedAgo }}</span>
                </TooltipContent>
              </Tooltip>
            </DropdownMenuItem>
            <!-- Asks every catalog's source now, however recent its last check; the
                 answer comes as a notice. Always drawn; disabled with the reason while a
                 check or an update runs, or when the account cannot change catalogs. -->
            <DropdownMenuItem
              class="text-xs cursor-pointer"
              data-testid="models-menu-check-catalogs"
              :disabled="checkCatalogUpdatesUnavailableReason !== null"
              @select.prevent="checkCatalogUpdates"
            >
              <Loader2
                v-if="catalogUpdatesChecking"
                class="h-4 w-4 mr-2 animate-spin"
                data-testid="models-menu-check-catalogs-loading"
              />
              <RefreshCw v-else class="h-4 w-4 mr-2" />
              Check for updates
              <DisabledReason
                :reason="catalogUpdatesChecking ? null : checkCatalogUpdatesUnavailableReason"
                test-id="models-menu-check-catalogs-reason"
              />
            </DropdownMenuItem>
            <DropdownMenuItem
              class="text-xs cursor-pointer"
              @click="$router.push({ name: RouteNames.Config, params: { tab: 'catalogs' } })"
            >
              <Library class="h-4 w-4 mr-2" />
              Catalogs
            </DropdownMenuItem>
          </DropdownMenuContent>
        </DropdownMenu>
      </div>
    </div>

    <!-- Error display -->
    <ApiFailureMessage v-if="error" :failure="error" class="rounded-md border border-destructive/50 bg-destructive/10 p-4 text-sm text-destructive" />

    <!-- Catalog load errors (individual YAML validation failures) -->
    <div v-if="loadErrors.length > 0" class="rounded-md border border-warning/50 bg-warning/10 p-4 text-sm">
      <div class="flex items-center gap-2 font-medium text-warning mb-2">
        <AlertTriangle class="h-4 w-4" />
        {{ loadErrors.length }} deploy profile{{ loadErrors.length > 1 ? 's' : '' }} failed to load
      </div>
      <ul class="space-y-1 text-muted-foreground">
        <li v-for="err in loadErrors" :key="err.deploy_profile_path" class="font-mono text-xs">
          <span class="font-semibold">{{ err.deploy_profile_path }}</span>: {{ err.error }}
        </li>
      </ul>
    </div>

    <!-- Loading state -->
    <div v-if="loading && configs.length === 0" class="flex justify-center py-12">
      <RefreshCw class="h-8 w-8 animate-spin text-muted-foreground" />
    </div>

    <!-- Model cards grid -->
    <div v-else-if="filteredConfigs.length > 0 && viewMode === 'grid'" class="grid grid-cols-1 md:grid-cols-2 lg:grid-cols-3 gap-4">
      <Card
        v-for="config in filteredConfigs"
        :key="config.deploy_profile_path"
        class="group relative flex flex-col overflow-hidden"
        :class="cardBorderClass(config.deploy_profile_path)"
        :data-testid="`deploy-profile-card-${config.deploy_profile_path}`"
      >
        <CardHeader class="pb-3">
          <div class="flex items-start justify-between gap-2">
            <div class="flex min-w-0 items-center gap-3">
              <!-- Vendor logo -->
              <ModelLogoTile :logo-url="config.display.logo_url" :alt="config.display.name" size="lg" />
              <div class="min-w-0">
                <CardTitle class="text-base flex items-center gap-1.5">
                  {{ config.display.name }}
                  <!-- The deploy profile checker found errors or warnings: a subtle
                       triangle that opens them. Drawn only when there is something to
                       show -- an exception to the always-drawn rule the human asked
                       for (#186); the full report, passes included, is always one step
                       away under "Check results" in the menu. -->
                  <button
                    v-if="config.check_errors + config.check_warnings > 0"
                    type="button"
                    class="inline-flex"
                    :title="checkTriangleTitle(config)"
                    :aria-label="checkTriangleTitle(config)"
                    :data-testid="`deploy-profile-check-triangle-${config.deploy_profile_path}`"
                    @click="openCheckDialog(config)"
                  >
                    <AlertTriangle
                      class="h-3.5 w-3.5"
                      :class="config.check_errors > 0 ? 'text-destructive/80' : 'text-amber-600/80'"
                    />
                  </button>
                </CardTitle>
                <!-- What the publisher highlights about this profile, right under its name. -->
                <p
                  v-if="config.display.subtitle"
                  class="text-sm text-muted-foreground"
                  data-testid="deploy-profile-subtitle"
                >{{ config.display.subtitle }}</p>
              </div>
            </div>
            <!-- The card's three actions, the same in list view: Deploy, Download, Edit,
                 grouped in the card's upper right corner. Edit opens the profile's
                 definition page, which holds the rest. The backing that keeps the card's
                 text from showing through fades with the buttons: in the dark theme the
                 card is translucent, and a backing always drawn would show as a block. -->
            <div class="absolute right-3 top-3 z-10 rounded-md bg-card transition-opacity duration-150 opacity-0 group-hover:opacity-100 focus-within:opacity-100 [@media(hover:none)]:opacity-100">
              <ModelCardActions
                :model-name="config.display.name"
                :edit-route="definitionRoute(config)"
                :data-testid="`model-actions-${config.deploy_profile_path}`"
                @deploy="openDeployPage(config)"
                @download="openDownloadTargetDialog(config)"
              />
            </div>
          </div>
        </CardHeader>

        <CardContent class="flex-1 space-y-3">
          <!-- Description -->
          <p class="text-sm text-muted-foreground line-clamp-3">
            {{ config.display.short_description }}
          </p>

          <!-- Issue warning for unsupported models -->
          <div
            v-if="config.display.maturity === 'unsupported' && config.issue_description"
            class="rounded-md border bg-muted/50 p-2"
          >
            <div class="flex items-start gap-2">
              <AlertTriangle class="h-4 w-4 text-muted-foreground flex-shrink-0 mt-0.5" />
              <p class="text-xs text-muted-foreground">
                {{ config.issue_description }}
              </p>
            </div>
          </div>

          <!-- Performance stats -->
          <div class="flex gap-2 flex-wrap">
            <div v-if="config.params_b" class="text-xs px-2 py-1 bg-muted rounded">
              <span class="text-muted-foreground">Par:</span>
              <span class="font-medium ml-1">{{ formatParams(config.params_b) }}</span><template v-if="config.active_params_b && config.active_params_b !== config.params_b"><span class="text-muted-foreground"> / </span><span class="font-medium">{{ formatParams(config.active_params_b) }}</span></template><span class="text-muted-foreground"> B</span>
            </div>
            <!-- The profile's measured speed, always drawn: for an embedding model, its
                 query latency / indexing throughput; else decode / prefill tokens per
                 second; each N/A with its reason when the profile did not measure it. -->
            <div
              v-if="config.embedding"
              class="text-xs px-2 py-1 bg-muted rounded"
              :data-testid="`deploy-profile-embedding-speed-${config.deploy_profile_path}`"
              :title="embeddingSpeedTitle(config)"
            >
              <span class="text-muted-foreground">Query:</span>
              <span
                class="ml-1"
                :class="config.embedding_query_latency_seconds !== null ? 'font-medium' : 'text-muted-foreground'"
                data-testid="deploy-profile-embedding-query-latency"
              >{{ config.embedding_query_latency_seconds !== null ? formatLatency(config.embedding_query_latency_seconds) : 'N/A' }}</span><span class="text-muted-foreground"> / Index:</span><span
                class="ml-1"
                :class="config.embedding_indexing_inputs_per_second !== null ? 'font-medium' : 'text-muted-foreground'"
                data-testid="deploy-profile-embedding-indexing"
              >{{ config.embedding_indexing_inputs_per_second !== null ? `${formatTps(config.embedding_indexing_inputs_per_second)}/s` : 'N/A' }}</span>
            </div>
            <div
              v-else
              class="text-xs px-2 py-1 bg-muted rounded"
              :data-testid="`deploy-profile-tps-${config.deploy_profile_path}`"
              :title="tpsTitle(config)"
            >
              <span class="text-muted-foreground">TPS:</span>
              <span
                class="ml-1"
                :class="config.tps_decode !== null ? 'font-medium' : 'text-muted-foreground'"
                data-testid="deploy-profile-tps-decode"
              >{{ config.tps_decode !== null ? formatTps(config.tps_decode) : 'N/A' }}</span><span class="text-muted-foreground"> / </span><span
                :class="config.tps_prefill !== null ? 'font-medium' : 'text-muted-foreground'"
                data-testid="deploy-profile-tps-prefill"
              >{{ config.tps_prefill !== null ? formatTps(config.tps_prefill) : 'N/A' }}</span>
            </div>
            <!-- An OCR benchmark's figures, beside the profile's measured speed,
                 always drawn for a model that takes images (it may read pages): one
                 page alone / the most pages per minute / the olmOCR-Bench score of
                 the full pass; each N/A with its reason when the profile has no OCR
                 benchmark or did not measure it. -->
            <div
              v-if="config.image_input"
              class="text-xs px-2 py-1 bg-muted rounded"
              :data-testid="`deploy-profile-ocr-speed-${config.deploy_profile_path}`"
              :title="ocrSpeedTitle(config)"
            >
              <span class="text-muted-foreground">Page:</span>
              <span
                class="ml-1"
                :class="config.ocr_seconds_per_page !== null ? 'font-medium' : 'text-muted-foreground'"
                data-testid="deploy-profile-ocr-seconds-per-page"
              >{{ config.ocr_seconds_per_page !== null ? `${smartRound(config.ocr_seconds_per_page)} s` : 'N/A' }}</span><span class="text-muted-foreground"> / </span><span
                :class="config.ocr_pages_per_minute !== null ? 'font-medium' : 'text-muted-foreground'"
                data-testid="deploy-profile-ocr-pages-per-minute"
              >{{ config.ocr_pages_per_minute !== null ? `${formatTps(config.ocr_pages_per_minute)} pages/min` : 'N/A' }}</span><span class="text-muted-foreground"> / </span><span
                :class="config.ocr_accuracy_score !== null ? 'font-medium' : 'text-muted-foreground'"
                data-testid="deploy-profile-ocr-accuracy"
              >{{ config.ocr_accuracy_score !== null ? `${formatShare(config.ocr_accuracy_score)} olmOCR-Bench` : 'N/A' }}</span>
            </div>
            <!-- A decision benchmark's figures, beside the profile's measured speed,
                 always drawn for a model that answers typed decisions: one decision
                 alone / the most decisions per second / the share of correct answers
                 of the full pass; each N/A with its reason when the profile has no
                 decision benchmark or did not measure it. -->
            <div
              v-if="config.decisions"
              class="text-xs px-2 py-1 bg-muted rounded"
              :data-testid="`deploy-profile-decision-speed-${config.deploy_profile_path}`"
              :title="decisionSpeedTitle(config)"
            >
              <span class="text-muted-foreground">Decision:</span>
              <span
                class="ml-1"
                :class="config.decision_seconds_per_decision !== null ? 'font-medium' : 'text-muted-foreground'"
                data-testid="deploy-profile-decision-seconds-per-decision"
              >{{ config.decision_seconds_per_decision !== null ? formatLatency(config.decision_seconds_per_decision) : 'N/A' }}</span><span class="text-muted-foreground"> / </span><span
                :class="config.decision_decisions_per_second !== null ? 'font-medium' : 'text-muted-foreground'"
                data-testid="deploy-profile-decision-decisions-per-second"
              >{{ config.decision_decisions_per_second !== null ? `${smartRound(config.decision_decisions_per_second)}/s` : 'N/A' }}</span><span class="text-muted-foreground"> / </span><span
                :class="config.decision_accuracy_score !== null ? 'font-medium' : 'text-muted-foreground'"
                data-testid="deploy-profile-decision-accuracy"
              >{{ config.decision_accuracy_score !== null ? `${formatShare(config.decision_accuracy_score)} correct` : 'N/A' }}</span>
            </div>
            <div v-if="config.context_length" class="text-xs px-2 py-1 bg-muted rounded">
              <span class="text-muted-foreground">Ctx:</span>
              <span class="font-medium ml-1">{{ formatContextLength(config.context_length) }}</span>
            </div>
            <div v-if="config.runtime" class="text-xs px-2 py-1 bg-muted rounded">
              <span class="font-medium">{{ formatRuntime(config.runtime) }}</span>
            </div>
            <!-- The profile's model.license: its tag, linking to the license text
                 when the profile names a URL. -->
            <component
              :is="config.license?.url ? 'a' : 'div'"
              v-if="config.license"
              :href="config.license.url ?? undefined"
              target="_blank"
              rel="noopener noreferrer"
              class="text-xs px-2 py-1 bg-muted rounded"
              :class="config.license.url ? 'hover:bg-accent transition-colors' : ''"
              :title="config.license.name"
            >
              <span class="text-muted-foreground">License:</span>
              <span class="font-medium ml-1">{{ formatLicenseTag(config.license.expression) }}</span>
            </component>
            <div v-if="config.gpu_count > 1" class="text-xs px-2 py-1 bg-muted rounded">
              <span class="font-medium">{{ config.gpu_count }} GPUs</span>
            </div>
          </div>

        </CardContent>

        <!-- Keep status outside padded content so it forms a full-width footer
             flush with the card edge. Aggregated across every inference node
             from the live model-weight inventory; no footer when the model is
             not on any inference node. -->
        <DeployProfileDeploymentStatus
          v-if="deployProfileDeploymentState.get(config.deploy_profile_path)"
          :state="deployProfileDeploymentState.get(config.deploy_profile_path)!"
        />
        <template v-else-if="modelArtifactStatusByConfigId.get(config.deploy_profile_path)">
          <RouterLink
            v-if="modelArtifactStatusByConfigId.get(config.deploy_profile_path)!.downloading_on.length > 0"
            :to="downloadsRouteFor(modelArtifactStatusByConfigId.get(config.deploy_profile_path)!.downloading_on)"
            class="flex w-full items-center justify-center gap-2 px-4 py-1.5 text-sm text-muted-foreground hover:underline"
          >
            <Download class="h-4 w-4 animate-pulse" />
            <span>Downloading...</span>
          </RouterLink>
          <RouterLink
            v-else-if="modelArtifactStatusByConfigId.get(config.deploy_profile_path)!.downloaded_on.length > 0"
            :to="{ name: RouteNames.Servers }"
            class="flex w-full items-center justify-center gap-2 px-4 py-1.5 text-sm text-muted-foreground hover:underline"
            :title="`Cached on ${modelArtifactStatusByConfigId.get(config.deploy_profile_path)!.downloaded_on.map(node => node.display_name).join(', ')}`"
            data-testid="model-cached-on-link"
          >
            <HardDrive class="h-4 w-4" />
            <span>{{ downloadedOnLabel(modelArtifactStatusByConfigId.get(config.deploy_profile_path)!.downloaded_on) }}</span>
          </RouterLink>
          <RouterLink
            v-else-if="modelArtifactStatusByConfigId.get(config.deploy_profile_path)!.failed_on.length > 0"
            :to="downloadsRouteFor(modelArtifactStatusByConfigId.get(config.deploy_profile_path)!.failed_on)"
            class="flex w-full items-center justify-center gap-2 px-4 py-1.5 text-sm text-destructive hover:underline"
            :title="downloadFailedTitle(modelArtifactStatusByConfigId.get(config.deploy_profile_path)!.failed_on)"
          >
            <AlertTriangle class="h-4 w-4 flex-shrink-0" />
            <span class="truncate">Download failed on {{ modelArtifactStatusByConfigId.get(config.deploy_profile_path)!.failed_on.map(f => f.display_name).join(', ') }}</span>
          </RouterLink>
        </template>
      </Card>
    </div>

    <!-- Model list table -->
    <div v-else-if="filteredConfigs.length > 0 && viewMode === 'list'" class="surface overflow-x-auto">
      <!-- NOSONAR Web:S5256 - TableHead components render as th -->
      <Table>
        <TableHeader>
          <TableRow>
            <TableHead class="min-w-[200px]">Model</TableHead>
            <TableHead class="text-right cursor-pointer select-none hover:text-foreground transition-colors" @click="toggleSort('params_b')">
              <span class="inline-flex items-center gap-1 justify-end">
                Total
                <ArrowUp v-if="sortColumn === 'params_b' && sortDirection === 'asc'" class="h-3.5 w-3.5" />
                <ArrowDown v-else-if="sortColumn === 'params_b' && sortDirection === 'desc'" class="h-3.5 w-3.5" />
                <ArrowUpDown v-else class="h-3.5 w-3.5 opacity-30" />
              </span>
            </TableHead>
            <TableHead class="text-right cursor-pointer select-none hover:text-foreground transition-colors" @click="toggleSort('active_params_b')">
              <span class="inline-flex items-center gap-1 justify-end">
                Active
                <ArrowUp v-if="sortColumn === 'active_params_b' && sortDirection === 'asc'" class="h-3.5 w-3.5" />
                <ArrowDown v-else-if="sortColumn === 'active_params_b' && sortDirection === 'desc'" class="h-3.5 w-3.5" />
                <ArrowUpDown v-else class="h-3.5 w-3.5 opacity-30" />
              </span>
            </TableHead>
            <TableHead class="text-right cursor-pointer select-none hover:text-foreground transition-colors" @click="toggleSort('tps_prefill')">
              <span class="inline-flex items-center gap-1 justify-end">
                Prompt
                <ArrowUp v-if="sortColumn === 'tps_prefill' && sortDirection === 'asc'" class="h-3.5 w-3.5" />
                <ArrowDown v-else-if="sortColumn === 'tps_prefill' && sortDirection === 'desc'" class="h-3.5 w-3.5" />
                <ArrowUpDown v-else class="h-3.5 w-3.5 opacity-30" />
              </span>
            </TableHead>
            <TableHead class="text-right cursor-pointer select-none hover:text-foreground transition-colors" @click="toggleSort('tps_decode')">
              <span class="inline-flex items-center gap-1 justify-end">
                Gen
                <ArrowUp v-if="sortColumn === 'tps_decode' && sortDirection === 'asc'" class="h-3.5 w-3.5" />
                <ArrowDown v-else-if="sortColumn === 'tps_decode' && sortDirection === 'desc'" class="h-3.5 w-3.5" />
                <ArrowUpDown v-else class="h-3.5 w-3.5 opacity-30" />
              </span>
            </TableHead>
            <TableHead class="text-right cursor-pointer select-none hover:text-foreground transition-colors" @click="toggleSort('context_length')">
              <span class="inline-flex items-center gap-1 justify-end">
                Context
                <ArrowUp v-if="sortColumn === 'context_length' && sortDirection === 'asc'" class="h-3.5 w-3.5" />
                <ArrowDown v-else-if="sortColumn === 'context_length' && sortDirection === 'desc'" class="h-3.5 w-3.5" />
                <ArrowUpDown v-else class="h-3.5 w-3.5 opacity-30" />
              </span>
            </TableHead>
            <TableHead>Runtime</TableHead>
            <TableHead>Quant</TableHead>
            <TableHead>License</TableHead>
            <TableHead class="text-center">MTP</TableHead>
            <TableHead class="text-center">GPUs</TableHead>
            <TableHead class="cursor-pointer select-none hover:text-foreground transition-colors" @click="toggleSort('release_date')">
              <span class="inline-flex items-center gap-1">
                Released
                <ArrowUp v-if="sortColumn === 'release_date' && sortDirection === 'asc'" class="h-3.5 w-3.5" />
                <ArrowDown v-else-if="sortColumn === 'release_date' && sortDirection === 'desc'" class="h-3.5 w-3.5" />
                <ArrowUpDown v-else class="h-3.5 w-3.5 opacity-30" />
              </span>
            </TableHead>
            <TableHead>Status</TableHead>
            <TableHead class="w-10"><span class="sr-only">Actions</span></TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          <TableRow v-for="config in filteredConfigs" :key="config.deploy_profile_path" class="group">
            <!-- Model name + logo -->
            <TableCell>
              <div class="flex items-center gap-3">
                <ModelLogoTile :logo-url="config.display.logo_url" :alt="config.display.name" size="sm" />
                <div class="min-w-0">
                  <div class="font-medium text-sm truncate flex items-center gap-1.5">
                    {{ config.display.name }}
                    <button
                      v-if="config.check_errors + config.check_warnings > 0"
                      type="button"
                      class="inline-flex"
                      :title="checkTriangleTitle(config)"
                      :aria-label="checkTriangleTitle(config)"
                      @click="openCheckDialog(config)"
                    >
                      <AlertTriangle
                        class="h-3.5 w-3.5"
                        :class="config.check_errors > 0 ? 'text-destructive/80' : 'text-amber-600/80'"
                      />
                    </button>
                  </div>
                  <div
                    v-if="config.display.subtitle"
                    class="text-xs text-muted-foreground truncate"
                  >{{ config.display.subtitle }}</div>
                  <div class="flex items-center gap-2">
                    <span v-if="config.release_date" class="text-xs text-muted-foreground">
                      {{ formatReleaseDate(config.release_date) }}
                    </span>
                  </div>
                </div>
              </div>
            </TableCell>
            <!-- Total params -->
            <TableCell class="text-right text-sm tabular-nums">
              <template v-if="config.params_b">{{ formatParams(config.params_b) }} B</template>
              <span v-else class="text-muted-foreground">--</span>
            </TableCell>
            <!-- Active params -->
            <TableCell class="text-right text-sm tabular-nums">
              <template v-if="config.active_params_b && config.active_params_b !== config.params_b">{{ formatParams(config.active_params_b) }} B</template>
              <template v-else-if="config.params_b">{{ formatParams(config.params_b) }} B</template>
              <span v-else class="text-muted-foreground">--</span>
            </TableCell>
            <!-- TPS Prompt (prefill) -->
            <TableCell class="text-right text-sm tabular-nums">
              <template v-if="config.tps_prefill !== null">{{ formatTps(config.tps_prefill) }}</template>
              <span v-else class="text-muted-foreground">--</span>
            </TableCell>
            <!-- TPS Gen (decode) -->
            <TableCell class="text-right text-sm tabular-nums">
              <template v-if="config.tps_decode !== null">{{ formatTps(config.tps_decode) }}</template>
              <span v-else class="text-muted-foreground">--</span>
            </TableCell>
            <!-- Context length -->
            <TableCell class="text-right text-sm tabular-nums">
              <template v-if="config.context_length">{{ formatContextLength(config.context_length) }}</template>
              <span v-else class="text-muted-foreground">--</span>
            </TableCell>
            <!-- Runtime -->
            <TableCell class="text-sm">
              <template v-if="config.runtime">{{ formatRuntime(config.runtime) }}</template>
              <span v-else class="text-muted-foreground">--</span>
            </TableCell>
            <!-- Weight format -->
            <TableCell class="text-sm">
              <template v-if="config.weight_format">{{ formatWeightFormat(config.weight_format) }}</template>
              <span v-else class="text-muted-foreground">--</span>
            </TableCell>
            <!-- Source licenses -->
            <TableCell class="text-sm">
              <div v-if="config.license" class="flex flex-wrap gap-1">
                <component
                  :is="config.license.url ? 'a' : 'span'"
                  :href="config.license.url ?? undefined"
                  target="_blank"
                  rel="noopener noreferrer"
                  class="text-[10px] px-1.5 py-0.5 bg-muted rounded"
                  :class="config.license.url ? 'hover:bg-accent transition-colors' : ''"
                  :title="config.license.name"
                >
                  {{ formatLicenseTag(config.license.expression) }}
                </component>
              </div>
              <span v-else class="text-muted-foreground">--</span>
            </TableCell>
            <!-- MTP -->
            <TableCell class="text-center">
              <CheckCircle v-if="config.mtp" class="h-4 w-4 mx-auto text-muted-foreground" />
              <Minus v-else class="h-4 w-4 mx-auto text-muted-foreground/40" />
            </TableCell>
            <!-- GPU count -->
            <TableCell class="text-sm text-center tabular-nums">
              <template v-if="config.gpu_count > 1">{{ config.gpu_count }} GPUs</template>
              <span v-else class="text-muted-foreground">1 GPU</span>
            </TableCell>
            <!-- Release date -->
            <TableCell class="text-sm tabular-nums whitespace-nowrap">
              <template v-if="config.release_date">{{ formatReleaseDate(config.release_date) }}</template>
              <span v-else class="text-muted-foreground">--</span>
            </TableCell>
            <!-- Status -->
            <TableCell>
              <div class="flex items-center gap-1.5 text-sm text-muted-foreground whitespace-nowrap">
                <DeployProfileDeploymentStatus
                  v-if="deployProfileDeploymentState.get(config.deploy_profile_path)"
                  :state="deployProfileDeploymentState.get(config.deploy_profile_path)!"
                  compact
                />
                <template v-else-if="modelArtifactStatusByConfigId.get(config.deploy_profile_path)?.downloading_on.length">
                  <RouterLink
                    :to="downloadsRouteFor(modelArtifactStatusByConfigId.get(config.deploy_profile_path)!.downloading_on)"
                    class="inline-flex items-center gap-2 hover:underline"
                  >
                    <Download class="h-3.5 w-3.5 animate-pulse" />
                    <span>Downloading</span>
                  </RouterLink>
                </template>
                <template v-else-if="modelArtifactStatusByConfigId.get(config.deploy_profile_path)?.downloaded_on.length">
                  <RouterLink
                    :to="{ name: RouteNames.Servers }"
                    class="inline-flex items-center gap-2 hover:underline"
                    :title="`Cached on ${modelArtifactStatusByConfigId.get(config.deploy_profile_path)!.downloaded_on.map(node => node.display_name).join(', ')}`"
                  >
                    <HardDrive class="h-3.5 w-3.5" />
                    <span>{{ downloadedOnLabel(modelArtifactStatusByConfigId.get(config.deploy_profile_path)!.downloaded_on) }}</span>
                  </RouterLink>
                </template>
                <template v-else-if="modelArtifactStatusByConfigId.get(config.deploy_profile_path)?.failed_on.length">
                  <RouterLink
                    :to="downloadsRouteFor(modelArtifactStatusByConfigId.get(config.deploy_profile_path)!.failed_on)"
                    class="inline-flex items-center gap-2 text-destructive hover:underline"
                    :title="downloadFailedTitle(modelArtifactStatusByConfigId.get(config.deploy_profile_path)!.failed_on)"
                  >
                    <AlertTriangle class="h-3.5 w-3.5" />
                    <span>Download failed on {{ modelArtifactStatusByConfigId.get(config.deploy_profile_path)!.failed_on.map(f => f.display_name).join(', ') }}</span>
                  </RouterLink>
                </template>
                <template v-else>
                  <Circle class="h-3.5 w-3.5" />
                  <span>--</span>
                </template>
              </div>
            </TableCell>
            <!-- Actions -->
            <!-- The row's actions, the same three as a card's: Deploy, Download, Edit. -->
            <TableCell class="text-right">
              <DropdownMenu>
                <DropdownMenuTrigger as-child>
                  <Button
                    variant="ghost"
                    size="icon"
                    class="h-7 w-7"
                    :title="`Actions for ${config.display.name}`"
                    :aria-label="`Actions for ${config.display.name}`"
                    :data-testid="`model-row-actions-${config.deploy_profile_path}`"
                  >
                    <MoreHorizontal class="h-4 w-4" />
                  </Button>
                </DropdownMenuTrigger>
                <DropdownMenuContent align="end" class="min-w-[180px]">
                  <DropdownMenuItem
                    class="text-xs cursor-pointer"
                    data-testid="model-row-action-deploy"
                    @click="openDeployPage(config)"
                  >
                    <Rocket class="h-3.5 w-3.5 mr-2" />
                    Deploy
                  </DropdownMenuItem>
                  <DropdownMenuItem
                    class="text-xs cursor-pointer"
                    data-testid="model-row-action-download"
                    @click="openDownloadTargetDialog(config)"
                  >
                    <Download class="h-3.5 w-3.5 mr-2" />
                    Download to an inference node
                  </DropdownMenuItem>
                  <DropdownMenuItem
                    class="text-xs cursor-pointer"
                    data-testid="model-row-action-edit"
                    :disabled="definitionRoute(config) === null"
                    @click="openDefinitionPage(config)"
                  >
                    <Info class="h-3.5 w-3.5 mr-2" />
                    Edit
                    <span
                      v-if="definitionRoute(config) === null"
                      class="pointer-events-auto ml-auto inline-flex cursor-help text-muted-foreground"
                      title="This profile was listed without its catalog, so its definition cannot be opened"
                      aria-label="This profile was listed without its catalog, so its definition cannot be opened"
                    >
                      <Info class="h-3.5 w-3.5" />
                    </span>
                  </DropdownMenuItem>
                </DropdownMenuContent>
              </DropdownMenu>
            </TableCell>
          </TableRow>
        </TableBody>
      </Table>
    </div>

    <!-- Empty state -->
    <div v-else class="text-center py-12">
      <Box class="h-12 w-12 mx-auto text-muted-foreground mb-4" />
      <p class="text-muted-foreground">No model configs found</p>
      <p class="text-sm text-muted-foreground mt-1">
        {{ configs.length > 0 ? 'Try selecting a different filter' : 'Add profiles to the model catalog' }}
      </p>
    </div>

    <!-- Which inference node downloads this model's weights and container images. -->
    <InferenceNodeTargetDialog
      v-model:open="downloadTargetDialogOpen"
      :config="downloadTargetConfig
        ? {
          deploy_profile_path: downloadTargetConfig.deploy_profile_path,
          model_catalog_id: downloadTargetConfig.model_catalog_id,
          display: downloadTargetConfig.display,
          sources: downloadTargetConfig.sources,
          images: downloadTargetConfig.images,
        }
        : null"
    />

    <!-- The deploy profile checker's report for one profile (#186) -->
    <DeployProfileCheckDialog
      v-if="checkDialogConfig !== null && checkDialogConfig.model_catalog_id !== null"
      v-model:open="checkDialogOpen"
      :model-catalog-id="checkDialogConfig.model_catalog_id"
      :deploy-profile-path="checkDialogConfig.deploy_profile_path"
      :profile-name="checkDialogConfig.display.name"
    />
  </div>
</template>

<script setup lang="ts">
import { ref, computed, watch, onActivated, onDeactivated } from 'vue'
import { useRoute, useRouter, type LocationQuery, type RouteLocationRaw } from 'vue-router'
import { useLiveStream, type DeployProfileDownloadStatus, type InferenceNodeReference } from '@/stores/liveStats'

// KeepAlive include (App.vue) matches by this component name so the catalog
// page stays cached across navigation; returning re-fires onActivated below.
defineOptions({ name: 'ModelsPage' })
import { RouteNames } from '@/router/route-names'
import { deployProfileRoute } from '@/router/deploy-profile-routes'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'

import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import DeployProfileDeploymentStatus from '@/components/DeployProfileDeploymentStatus.vue'
import { deploymentStateByDeployProfilePath } from '@/utils/inferenceServiceReplicaPhases'
import InferenceNodeTargetDialog from '@/components/InferenceNodeTargetDialog.vue'
import ModelCardActions from '@/components/ModelCardActions.vue'
import ModelLogoTile from '@/components/ModelLogoTile.vue'
import DeployProfileCheckDialog from '@/components/DeployProfileCheckDialog.vue'
import { DropdownMenu, DropdownMenuTrigger, DropdownMenuContent, DropdownMenuItem, DropdownMenuLabel, DropdownMenuPortal, DropdownMenuSeparator } from '@/components/ui/dropdown-menu'
import DropdownMenuSub from '@/components/ui/dropdown-menu/DropdownMenuSub.vue'
import DropdownMenuSubContent from '@/components/ui/dropdown-menu/DropdownMenuSubContent.vue'
import DropdownMenuSubTrigger from '@/components/ui/dropdown-menu/DropdownMenuSubTrigger.vue'
import {
  RefreshCw,
  Box,
  Download,
  CheckCircle,
  HardDrive,
  Circle,
  FlaskConical,
  AlertTriangle,
  Archive,
  LayoutGrid,
  List,
  Minus,
  ArrowUpDown,
  ArrowUp,
  ArrowDown,
  Menu,
  Search,
  Check,
  Library,
  Loader2,
  Info,
  MoreHorizontal,
  Rocket,
  Shapes,
  BadgeCheck,
  Cpu,
  CircuitBoard,
  Scale,
  RotateCcw,
} from 'lucide-vue-next'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import { useModelCatalogUpdates } from '@/composables/useModelCatalogUpdates'
import { catalogOrDraftLabel } from '@/utils/modelCatalogSources'
import {
  type DeployProfileModelImage,
  type DeployProfileModelWeightSource,
} from '@/utils/modelArtifactPhases'
import { smartRound } from '@/utils/formatTokenCount'
import {
  formatMeasuredOn,
  formatShare,
  type DeployProfileDecisionBenchmark,
  type DeployProfileEmbeddingBenchmark,
  type DeployProfileOcrBenchmark,
} from '@/utils/deployProfileOverview'
import { deriveModelModalities } from '@/utils/modelModalities'
import {
  fetchModelCatalogDeployProfiles,
  type DeployProfileDisplay,
  type DeployProfileFilterOptions,
  type ModelCatalogLoadError,
} from '@/utils/modelCatalogDeployProfiles'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import DisabledReason from '@/components/DisabledReason.vue'
import FilterResetMenuItem from '@/components/FilterResetMenuItem.vue'
import { apiFailureOf, type ApiFailure } from '@/utils/error'

/** A profile's `model.license`, as the catalog listing sends it. */
/** One of the profile's benchmark files (`benchmarks/*.yaml`), as the listing sends it. */
interface DeployProfileBenchmark {
  path: string
  measured_on: string
  measured_by?: string
  subject: { hardware: { gpu: { product: string; count: number } }; engine: { image: string }; compose_sha256: string }
  results: {
    workload: string
    stop_reason: string
    plateau_concurrency?: number
    levels: Record<string, (number | null)[]>
  }[]
}

interface ProfileLicense {
  expression: string
  name: string
  url: string | null
}

interface DeployProfile {
  /** The profile's directory from its repository's root. */
  deploy_profile_path: string
  /** The model catalog this profile was listed from; a deploy profile path is unique
   * only within its catalog, so deploying names the pair. */
  model_catalog_id: string | null
  /** The marker's display block: name, subtitle, logo, short description, maturity
   * and author, under the marker's own keys. */
  display: DeployProfileDisplay
  issue_description: string | null
  /** How many errors and warnings the deploy profile checker reports for this profile
   * (#186); the report itself is read when its dialog opens. Information only. */
  check_errors: number
  check_warnings: number
  tested_on: string[]  // List of hardware IDs this config was tested on
  params_b: number | null  // Total parameters in billions
  active_params_b: number | null  // Active parameters per forward pass (MoE)
  moe: boolean
  embedding: boolean
  multimodal: boolean
  /** The model takes image input: an OCR benchmark can measure it. */
  image_input: boolean
  /** The model answers typed decisions (POST /v1/decisions): a decision benchmark can
   * measure it. */
  decisions: boolean
  reasoning: boolean
  tool_use: boolean
  mtp: boolean
  /** The engine's speculative decoding technique (MTP, DFlash, ...) or null. */
  speculative_decoding: string | null
  /** Every benchmark file of the profile that reads, newest first; empty when it has none. */
  benchmarks: DeployProfileBenchmark[]
  /** The path of the benchmark file the card's figures come from, or null without one. */
  shown_benchmark_path: string | null
  /** Decode tokens per second of one request alone (max-decode at concurrency 1), or
   * null when the shown benchmark did not measure it. */
  tps_decode: number | null
  /** Prefill tokens per second at concurrency 1 (max-prefill), or null when the shown
   * benchmark did not measure it. */
  tps_prefill: number | null
  /** The concurrency where mixed-load's throughput stopped growing, or null. */
  plateau_concurrency: number | null
  /** Every embeddings benchmark file of the profile, newest first. */
  embedding_benchmarks: DeployProfileEmbeddingBenchmark[]
  /** The embeddings benchmark the card's embeddings figures come from, or null. */
  shown_embedding_benchmark_path: string | null
  /** How long one search question waits for its vector alone (embed-text-query, p50 at
   * concurrency 1), in seconds; null when the shown benchmark did not measure it. */
  embedding_query_latency_seconds: number | null
  /** The most document chunks one replica embeds per second (embed-text-indexing); null
   * when the shown benchmark did not measure it. */
  embedding_indexing_inputs_per_second: number | null
  /** Every OCR benchmark file of the profile, newest first. */
  ocr_benchmarks: DeployProfileOcrBenchmark[]
  /** The OCR benchmark the card's OCR figures come from, or null. */
  shown_ocr_benchmark_path: string | null
  /** How long one page waits for its text alone (seconds_per_page_p50 at concurrency 1),
   * in seconds; null when the shown OCR benchmark did not measure it. */
  ocr_seconds_per_page: number | null
  /** The most pages one replica reads per minute; null when the shown OCR benchmark did
   * not measure it. */
  ocr_pages_per_minute: number | null
  /** The olmOCR-Bench score of the shown OCR benchmark's full pass (the mean of the
   * checker's groups), from 0 to 1; null when it made no full pass or could not be scored. */
  ocr_accuracy_score: number | null
  /** Every decision benchmark file of the profile, newest first. */
  decision_benchmarks: DeployProfileDecisionBenchmark[]
  /** The decision benchmark the card's decision figures come from, or null. */
  shown_decision_benchmark_path: string | null
  /** How long one decision waits for its answer alone (seconds_per_decision_p50 at
   * concurrency 1), in seconds; null when the shown decision benchmark did not measure it. */
  decision_seconds_per_decision: number | null
  /** The most decisions one replica answers per second; null when the shown decision
   * benchmark did not measure it. */
  decision_decisions_per_second: number | null
  /** The share of the cases the shown decision benchmark's full pass answered with
   * their gold answer, from 0 to 1; null when it made no full pass. */
  decision_accuracy_score: number | null
  context_length: number | null
  runtime: string | null
  /** The model name this deploy profile declares: every inference service deployed
   * from it answers to this name. */
  routing_model_id: string | null
  weight_format: string | null
  gpu_count: number
  release_date: string | null  // Model release date (YYYY-MM-DD)
  /** The profile's `model.license`, or null when it states none. */
  license: ProfileLicense | null
  /** Model weights this config needs; `model_weights_cache_key` is the directory name
   * on an inference node and what ModelArtifactsPanel shows. */
  sources: DeployProfileModelWeightSource[]
  /** Container images this config needs on an inference node; `model_image_id`
   * is the image reference without digest. */
  images: DeployProfileModelImage[]
}

const router = useRouter()
const currentRoute = useRoute()
const loading = ref(false)
const error = ref<ApiFailure | null>(null)
const configs = ref<DeployProfile[]>([])
const loadErrors = ref<ModelCatalogLoadError[]>([])
/** What the list can be filtered by and what the inference nodes have; null until the
 * control plane answered. */
const filterOptions = ref<DeployProfileFilterOptions | null>(null)

// Catalog metadata comes from REST (cheap, static); where a config's model
// weights and container images are downloaded, downloading or failed is the
// control plane's verdict per deploy profile, sent on the
// `model_artifact_inventory` live channel. Where a config is deployed,
// deploying or failed comes from the `inference_service_inventory` live
// channel, below.
const liveStats = useLiveStream('model_artifact_inventory')
const modelArtifactStatusByConfigId = computed(() => {
  const byConfigId = new Map<string, DeployProfileDownloadStatus>()
  const statuses = liveStats.modelArtifactInventory?.deploy_profile_download_statuses ?? []
  for (const config of configs.value) {
    const status = statuses.find((candidate) =>
      candidate.deploy_profile_path === config.deploy_profile_path && candidate.model_catalog_id === config.model_catalog_id)
    if (status !== undefined) byConfigId.set(config.deploy_profile_path, status)
  }
  return byConfigId
})
// Where every deploy profile is deployed, derived in the browser from the one
// inference service inventory payload -- there is no second channel and no polling.
useLiveStream('inference_service_inventory')
const deployProfileDeploymentState = computed(
  () => deploymentStateByDeployProfilePath(liveStats.inferenceServiceInventory),
)
/** The maturity the list shows by default: stable profiles only. */
const DEFAULT_MATURITY = 'stable'
const selectedMaturity = ref(DEFAULT_MATURITY)
const selectedLicense = ref('')
// The GPU counts and hardware products ticked. Null until the page has a selection:
// from the address, from the last visit, or else the control plane's filter options
// (what the registered inference nodes have) once the list answered. An empty set
// filters nothing.
const selectedGpuCounts = ref<Set<number> | null>(null)
const selectedHardwareProductIds = ref<Set<string> | null>(null)
// The model catalogs ticked, the same way: by default the official deployment catalog
// (the control plane's filter options), or what the address names.
const selectedCatalogIds = ref<Set<string> | null>(null)

/** The look of a filter's icon button inside the filter group (style.css
 * `.control-group-item`), and of the dot that marks a filter changed from its default. */
const FILTER_TRIGGER_CLASS = 'control-group-item w-8'
const FILTER_CHANGED_DOT_CLASS = 'absolute right-1 top-1 h-1.5 w-1.5 rounded-full bg-foreground'

function sameMembers<T>(selected: Set<T> | null, preselected: readonly T[] | undefined): boolean {
  if (selected === null || preselected === undefined) return true
  return selected.size === preselected.length && preselected.every((member) => selected.has(member))
}

/** The GPU and hardware filters differ from what the inference nodes have. */
const gpuFilterChanged = computed(
  () => !sameMembers(selectedGpuCounts.value, filterOptions.value?.gpu_counts_that_fit_an_inference_node),
)
const hardwareFilterChanged = computed(
  () => !sameMembers(selectedHardwareProductIds.value, filterOptions.value?.hardware_product_ids_on_inference_nodes),
)
const catalogFilterChanged = computed(
  () => !sameMembers(selectedCatalogIds.value, filterOptions.value?.official_deployment_catalog_ids),
)
const maturityFilterChanged = computed(() => selectedMaturity.value !== DEFAULT_MATURITY)
const licenseFilterChanged = computed(() => selectedLicense.value !== '')
const anyFilterChanged = computed(() =>
  catalogFilterChanged.value || modalityFilterChanged.value || maturityFilterChanged.value || gpuFilterChanged.value
  || hardwareFilterChanged.value || licenseFilterChanged.value,
)

// Each filter back to its default: no modality and no license chosen, stable
// profiles, the official deployment catalog, and the GPU counts and hardware products
// the registered inference nodes have (the control plane's filter options; left as they
// are until it answered).
function resetCatalogFilter(): void {
  const options = filterOptions.value
  if (options !== null) selectedCatalogIds.value = new Set(options.official_deployment_catalog_ids)
}
function resetModalityFilter(): void {
  selectedModalities.value = new Set()
}
function resetMaturityFilter(): void {
  selectedMaturity.value = DEFAULT_MATURITY
}
function resetLicenseFilter(): void {
  selectedLicense.value = ''
}
function resetGpuFilter(): void {
  const options = filterOptions.value
  if (options !== null) selectedGpuCounts.value = new Set(options.gpu_counts_that_fit_an_inference_node)
}
function resetHardwareFilter(): void {
  const options = filterOptions.value
  if (options !== null) selectedHardwareProductIds.value = new Set(options.hardware_product_ids_on_inference_nodes)
}
function resetAllFilters(): void {
  resetCatalogFilter()
  resetModalityFilter()
  resetMaturityFilter()
  resetGpuFilter()
  resetHardwareFilter()
  resetLicenseFilter()
}

const availableLicenseOptions = computed(() => {
  const licenseLabels = new Set<string>()
  for (const config of configs.value) {
    if (config.license) licenseLabels.add(formatLicenseTag(config.license.expression))
  }
  return [...licenseLabels].sort((first, second) => first.localeCompare(second))
})

const selectedMaturityLabel = computed(() => {
  const map: Record<string, string> = {
    '': 'All',
    stable: 'Stable',
    experimental: 'Experimental',
    unsupported: 'Unsupported',
    deprecated: 'Deprecated',
  }
  return map[selectedMaturity.value] ?? 'All'
})

function gpuCountLabel(gpuCount: number): string {
  if (gpuCount === 0) return 'No GPU'
  return gpuCount === 1 ? '1 GPU' : `${gpuCount} GPUs`
}

const selectedGpuLabel = computed(() => {
  const selected = [...(selectedGpuCounts.value ?? [])].sort((first, second) => first - second)
  if (selected.length === 0) return 'any'
  return selected.map(String).join(', ')
})

function toggleGpuCount(gpuCount: number) {
  const next = new Set(selectedGpuCounts.value ?? [])
  if (next.has(gpuCount)) next.delete(gpuCount)
  else next.add(gpuCount)
  selectedGpuCounts.value = next
}

/** A catalog named as Configuration → Catalogs names it; its id when the control plane
 * does not list it (a disabled or removed catalog named in the address). */
function catalogName(modelCatalogId: string): string {
  const catalogs = filterOptions.value?.model_catalogs ?? []
  const catalog = catalogs.find((option) => option.model_catalog_id === modelCatalogId)
  return catalog === undefined ? modelCatalogId : catalogOrDraftLabel(catalog, catalogs)
}

const selectedCatalogLabel = computed(() => {
  const selected = [...(selectedCatalogIds.value ?? [])]
  if (selected.length === 0) return 'any'
  return selected.map(catalogName).sort((first, second) => first.localeCompare(second)).join(', ')
})

function toggleCatalog(modelCatalogId: string) {
  const next = new Set(selectedCatalogIds.value ?? [])
  if (next.has(modelCatalogId)) next.delete(modelCatalogId)
  else next.add(modelCatalogId)
  selectedCatalogIds.value = next
}

function hardwareProductName(hardwareProductId: string): string {
  const option = filterOptions.value?.hardware_products.find(
    (product) => product.hardware_product_id === hardwareProductId,
  )
  return option?.display_name ?? hardwareProductId
}

const selectedHardwareLabel = computed(() => {
  const selected = [...(selectedHardwareProductIds.value ?? [])].sort((left, right) => left.localeCompare(right))
  if (selected.length === 0) return 'any'
  return selected.map(hardwareProductName).join(', ')
})

function toggleHardwareProduct(hardwareProductId: string) {
  const next = new Set(selectedHardwareProductIds.value ?? [])
  if (next.has(hardwareProductId)) next.delete(hardwareProductId)
  else next.add(hardwareProductId)
  selectedHardwareProductIds.value = next
}
const viewMode = ref<'grid' | 'list'>('grid')
const searchQuery = ref('')
const selectedModalities = ref<Set<string>>(new Set())

// The menu lists them in this order; Tools first, the filter asked for most.
const MODALITY_LABELS: Record<string, string> = {
  tools: 'Tools',
  vision: 'Vision',
  audio: 'Audio',
  transcription: 'Transcription',
  'audio-gen': 'Audio Gen',
  'image-gen': 'Image Gen',
  ocr: 'OCR',
  embeddings: 'Embeddings',
  reranking: 'Reranking',
}

const selectedModalityLabel = computed(() => {
  if (selectedModalities.value.size === 0) return 'any'
  return [...selectedModalities.value].map(m => MODALITY_LABELS[m] ?? m).join(', ')
})
const modalityFilterChanged = computed(() => selectedModalities.value.size > 0)

function toggleModality(modality: string) {
  const next = new Set(selectedModalities.value)
  if (next.has(modality)) {
    next.delete(modality)
  } else {
    next.add(modality)
  }
  selectedModalities.value = next
}

// Modality rules live in utils/modelModalities.ts (shared with the playground).

// Table sort state
type SortColumn = 'params_b' | 'active_params_b' | 'tps_prefill' | 'tps_decode' | 'context_length' | 'release_date'
type SortDirection = 'asc' | 'desc'

const sortColumn = ref<SortColumn>('release_date')
const sortDirection = ref<SortDirection>('desc')

function toggleSort(column: SortColumn) {
  if (sortColumn.value === column) {
    sortDirection.value = sortDirection.value === 'asc' ? 'desc' : 'asc'
  } else {
    sortColumn.value = column
    sortDirection.value = 'desc'
  }
}

function sortValue(config: DeployProfile, column: SortColumn): number | string | null {
  switch (column) {
    case 'params_b': return config.params_b
    case 'active_params_b': return config.active_params_b ?? config.params_b
    case 'tps_prefill': return config.tps_prefill
    case 'tps_decode': return config.tps_decode
    case 'context_length': return config.context_length
    case 'release_date': return config.release_date
  }
}

// Download target dialog state (which inference node downloads the weights)
const downloadTargetDialogOpen = ref(false)
const downloadTargetConfig = ref<DeployProfile | null>(null)

// Source license dialog state
const checkDialogOpen = ref(false)
const checkDialogConfig = ref<DeployProfile | null>(null)

function openCheckDialog(config: DeployProfile) {
  checkDialogConfig.value = config
  checkDialogOpen.value = true
}

function checkTriangleTitle(config: DeployProfile): string {
  const parts: string[] = []
  if (config.check_errors > 0) parts.push(`${config.check_errors} error${config.check_errors === 1 ? '' : 's'}`)
  if (config.check_warnings > 0) parts.push(`${config.check_warnings} warning${config.check_warnings === 1 ? '' : 's'}`)
  return `Check results: ${parts.join(', ')}. Information only; the model can still be deployed.`
}


// Filtered and sorted configs
const filteredConfigs = computed(() => {
  let result = configs.value

  // Filter by model catalog: a profile matches when its catalog is ticked.
  const catalogIds = selectedCatalogIds.value
  if (catalogIds !== null && catalogIds.size > 0) {
    result = result.filter(c => c.model_catalog_id !== null && catalogIds.has(c.model_catalog_id))
  }

  // Filter by hardware product: a profile matches when it is tested on a ticked one.
  const hardwareProductIds = selectedHardwareProductIds.value
  if (hardwareProductIds !== null && hardwareProductIds.size > 0) {
    result = result.filter(c => c.tested_on.some(product => hardwareProductIds.has(product)))
  }

  // Filter by maturity status
  if (selectedMaturity.value) {
    result = result.filter(c => c.display.maturity === selectedMaturity.value)
  } else {
    // "All" shows only stable and experimental (not unsupported/deprecated), and a
    // profile without a maturity: one whose label is of a later release than this
    // control plane. It deploys the same, so it must be findable here.
    result = result.filter(
      c => c.display.maturity === 'stable' || c.display.maturity === 'experimental' || c.display.maturity === null,
    )
  }

  // Filter by GPU count: a profile matches when its GPU count is ticked.
  const gpuCounts = selectedGpuCounts.value
  if (gpuCounts !== null && gpuCounts.size > 0) {
    result = result.filter(c => gpuCounts.has(c.gpu_count))
  }

  // A multi-source card matches when any source has the selected license label.
  if (selectedLicense.value) {
    result = result.filter(config =>
      config.license !== null && formatLicenseTag(config.license.expression) === selectedLicense.value
    )
  }

  // Filter by search query -- also matches tag-like fields
  if (searchQuery.value.trim()) {
    const q = searchQuery.value.trim().toLowerCase()
    result = result.filter(c =>
      c.display.name.toLowerCase().includes(q) ||
      c.display.subtitle?.toLowerCase().includes(q) ||
      c.display.short_description.toLowerCase().includes(q) ||
      c.deploy_profile_path.toLowerCase().includes(q) ||
      c.runtime?.toLowerCase().includes(q) ||
      c.weight_format?.toLowerCase().includes(q) ||
      (c.context_length && formatContextLength(c.context_length).toLowerCase().includes(q)) ||
      c.display.maturity?.toLowerCase().includes(q) ||
      (c.reasoning && 'reasoning'.includes(q)) ||
      (c.tool_use && ('tool use'.includes(q) || 'tool_use'.includes(q) || 'tool use'.includes(q))) ||
      (c.multimodal && 'multimodal'.includes(q)) ||
      (c.embedding && ('embedding'.includes(q) || 'embeddings'.includes(q))) ||
      (c.mtp && 'mtp'.includes(q)) ||
      (c.speculative_decoding !== null && c.speculative_decoding.includes(q))
    )
  }

  // Filter by modalities
  if (selectedModalities.value.size > 0) {
    result = result.filter(c => {
      const mods = deriveModelModalities(c)
      return [...selectedModalities.value].some(m => mods.has(m))
    })
  }

  // Dynamic sort — nulls always last regardless of direction
  const dir = sortDirection.value === 'asc' ? 1 : -1
  const col = sortColumn.value
  result = [...result].sort((a, b) => {
    const aVal = sortValue(a, col)
    const bVal = sortValue(b, col)
    if (aVal == null && bVal == null) return 0
    if (aVal == null) return 1
    if (bVal == null) return -1
    if (typeof aVal === 'string' && typeof bVal === 'string') return dir * aVal.localeCompare(bVal)
    return dir * ((aVal as number) - (bVal as number))
  })

  return result
})

// Parameter counts in billions round like token counts: one decimal below 10
// ("7.8 B"), a whole number from 10 ("28 B").
function formatParams(value: number): string {
  return smartRound(value)
}

// Threshold 0: context lengths always round to an integer, and the
// lowercase "k" is deliberate display convention on this page.
function formatContextLength(length: number): string {
  if (length >= 1000000) return `${smartRound(length / 1000000, 0)}M`
  if (length >= 1000) return `${smartRound(length / 1000, 0)}k`
  return String(length)
}

function formatTps(tps: number): string {
  return Math.round(tps).toLocaleString('en-US')
}

/** A latency in seconds as a reader compares it: 11 ms, 1.2 s. */
function formatLatency(seconds: number): string {
  return seconds < 1 ? `${Math.round(seconds * 1000)} ms` : `${smartRound(seconds)} s`
}

/** The embeddings fact's hover text: what the two figures are and when they were
 * measured, or why there is none. */
function embeddingSpeedTitle(config: DeployProfile): string {
  const shown = config.embedding_benchmarks.find(benchmark => benchmark.path === config.shown_embedding_benchmark_path)
  if (shown === undefined) {
    return 'Query latency / indexing throughput: N/A, this profile has no embeddings benchmark file'
  }
  const query = config.embedding_query_latency_seconds !== null
    ? 'how long one search question waits alone (embed-text-query, p50)'
    : 'query latency N/A (embed-text-query was not measured)'
  const indexing = config.embedding_indexing_inputs_per_second !== null
    ? 'the most chunks of about 500 tokens one replica embeds per second (embed-text-indexing)'
    : 'indexing N/A (embed-text-indexing was not measured)'
  const gpu = `${shown.subject.hardware.gpu.count} x ${shown.subject.hardware.gpu.product}`
  return `${query} / ${indexing}, measured ${formatMeasuredOn(shown.measured_on)} on ${gpu}`
}

/** The OCR fact's hover text: what the two figures are and when they were measured. */
function ocrSpeedTitle(config: DeployProfile): string {
  const shown = config.ocr_benchmarks.find(benchmark => benchmark.path === config.shown_ocr_benchmark_path)
  if (shown === undefined) {
    return 'One page alone / pages per minute / olmOCR-Bench score: N/A, this profile has no OCR benchmark file'
  }
  const page = config.ocr_seconds_per_page !== null
    ? 'how long one page waits for its text alone (p50)'
    : 'one page N/A (no level of one page alone was measured)'
  const pages = config.ocr_pages_per_minute !== null
    ? 'the most pages one replica reads per minute'
    : 'pages per minute N/A (no level was measured)'
  const accuracy = config.ocr_accuracy_score !== null
    ? 'the olmOCR-Bench score of every page read once (the mean of the checker\'s test groups, as published scores are)'
    : 'olmOCR-Bench score N/A (the run made no full pass over every page, or the checker could not score it)'
  const gpu = `${shown.subject.hardware.gpu.count} x ${shown.subject.hardware.gpu.product}`
  return `${page} / ${pages} / ${accuracy}, measured ${formatMeasuredOn(shown.measured_on)} on ${gpu}`
}

/** The decision fact's hover text: what the three figures are and when they were
 * measured, or why there is none. */
function decisionSpeedTitle(config: DeployProfile): string {
  const shown = config.decision_benchmarks.find(benchmark => benchmark.path === config.shown_decision_benchmark_path)
  if (shown === undefined) {
    return 'One decision alone / decisions per second / correct answers: N/A, this profile has no decision benchmark file'
  }
  const single = config.decision_seconds_per_decision !== null
    ? 'how long one typed decision waits for its answer alone (p50)'
    : 'one decision N/A (no level of one decision alone was measured)'
  const rate = config.decision_decisions_per_second !== null
    ? 'the most decisions one replica answers per second'
    : 'decisions per second N/A (no level was measured)'
  const accuracy = config.decision_accuracy_score !== null
    ? 'the share of correct answers over every case of the benchmark'
    : 'correct answers N/A (the run made no full pass over every case)'
  const gpu = `${shown.subject.hardware.gpu.count} x ${shown.subject.hardware.gpu.product}`
  return `${single} / ${rate} / ${accuracy}, measured ${formatMeasuredOn(shown.measured_on)} on ${gpu}`
}

/** The TPS fact's hover text: what the two figures are and when they were measured, or
 * why there is none. The reason for an absent figure is the profile's own record. */
function tpsTitle(config: DeployProfile): string {
  const shown = config.benchmarks.find(benchmark => benchmark.path === config.shown_benchmark_path)
  if (shown === undefined) {
    return 'Tokens per second, decode / prefill: N/A, this profile has no benchmark file'
  }
  const decode = config.tps_decode !== null
    ? 'the fastest decode of one request alone in any workload'
    : 'decode N/A (no workload measured one request alone)'
  const prefill = config.tps_prefill !== null
    ? 'the fastest prefill at concurrency 1 in any workload'
    : 'prefill N/A (no workload measured one request alone)'
  const plateau = config.plateau_concurrency !== null
    ? `, throughput stops growing at ${config.plateau_concurrency} concurrent requests`
    : ''
  const gpu = `${shown.subject.hardware.gpu.count} x ${shown.subject.hardware.gpu.product}`
  return `Tokens per second, ${decode} / ${prefill}, measured ${formatMeasuredOn(shown.measured_on)} on ${gpu}${plateau}`
}

const RUNTIME_DISPLAY_NAMES: Record<string, string> = {
  'vllm': 'vLLM',
  'sglang': 'SGLang',
  'llama.cpp': 'llama.cpp',
  'diffusers': 'Diffusers',
  'ltx-pipelines': 'LTX Pipelines',
  'onnxruntime': 'ONNX',
  'colpali-engine': 'ColPali',
  'paddleocr': 'PaddleOCR',
}

function formatRuntime(runtime: string): string {
  return RUNTIME_DISPLAY_NAMES[runtime] ?? runtime
}

const WEIGHT_FORMAT_DISPLAY_NAMES: Record<string, string> = {
  'bf16': 'BF16',
  'bfloat16': 'BF16',
  'float16': 'FP16',
  'float32': 'FP32',
  'fp4': 'FP4',
  'fp8': 'FP8',
  'fp8-compressed-tensors': 'FP8',
  'fp8-dynamic': 'FP8',
  'nvfp4': 'NVFP4',
  'nvfp4-modelopt': 'NVFP4',
  'nvfp4-pack-quantized': 'NVFP4',
  'bnb-nf4': 'NF4',
  'gguf-q4_k_m': 'Q4_K_M',
  'gguf-q6_k_xl': 'Q6_K_XL',
  'gguf-q8_0': 'Q8_0',
  'gguf-mxfp4_moe': 'MXFP4',
  'awq': 'AWQ',
  'safetensors': 'FP16',
}

function formatWeightFormat(format: string): string {
  return WEIGHT_FORMAT_DISPLAY_NAMES[format] ?? format.toUpperCase()
}

function formatReleaseDate(dateStr: string): string {
  // Display as "YYYY MM DD" format
  return dateStr.replace(/-/g, ' ')
}

async function fetchConfigs() {
  loading.value = true
  error.value = null

  try {
    const listed = await fetchModelCatalogDeployProfiles<DeployProfile>()
    configs.value = listed.deployProfiles
    loadErrors.value = listed.errors
    if (listed.filterOptions === null) {
      throw new Error(
        'The model catalog list carried no filter_options, so the catalog, GPU and hardware filters cannot be offered',
      )
    }
    filterOptions.value = listed.filterOptions
    // First visit: tick the official deployment catalog and what the registered
    // inference nodes have.
    if (selectedCatalogIds.value === null) {
      selectedCatalogIds.value = new Set(listed.filterOptions.official_deployment_catalog_ids)
    }
    if (selectedGpuCounts.value === null) {
      selectedGpuCounts.value = new Set(listed.filterOptions.gpu_counts_that_fit_an_inference_node)
    }
    if (selectedHardwareProductIds.value === null) {
      selectedHardwareProductIds.value = new Set(listed.filterOptions.hardware_product_ids_on_inference_nodes)
    }
  } catch (err: unknown) {
    error.value = apiFailureOf(err, 'The model catalog could not be loaded')
    console.error('Failed to fetch catalog:', err)
  } finally {
    loading.value = false
  }
}

function openDownloadTargetDialog(config: DeployProfile) {
  downloadTargetConfig.value = config
  downloadTargetDialogOpen.value = true
}

/** Deploy opens the profile on its own page, where the operator builds the inference
 * service's replicas: on which inference nodes and GPUs. */
function openDeployPage(config: DeployProfile) {
  void router.push({
    name: RouteNames.Deploy,
    query: {
      ...(config.model_catalog_id ? { catalog: config.model_catalog_id } : {}),
      profile: config.deploy_profile_path,
    },
  })
}

/** The card border says at a glance where a model stands: the primary highlight
 * when a replica of it runs on an inference node, a brighter neutral border when
 * its artifacts sit downloaded on one, the default border otherwise. */
function cardBorderClass(configId: string): string {
  if ((deployProfileDeploymentState.value.get(configId)?.deployedOn.length ?? 0) > 0) {
    return 'border-primary'
  }
  if ((modelArtifactStatusByConfigId.value.get(configId)?.downloaded_on.length ?? 0) > 0) {
    return 'border-foreground/40'
  }
  return ''
}

function downloadedOnLabel(inferenceNodes: InferenceNodeReference[]): string {
  const count = inferenceNodes.length
  return `Cached on ${count} inference node${count === 1 ? '' : 's'}`
}

function downloadFailedTitle(failedOn: (InferenceNodeReference & { message: string })[]): string {
  return failedOn.map((failure) => `${failure.display_name}: ${failure.message}`).join('\n\n')
}

/** The Downloads page for exactly one involved inference node; the all-nodes
 * page when several inference nodes are involved.
 */
function downloadsRouteFor(inferenceNodes: InferenceNodeReference[]): RouteLocationRaw {
  const distinctIds = new Set(inferenceNodes.map((ref) => ref.inference_node_id))
  if (distinctIds.size === 1) {
    return {
      name: RouteNames.InferenceNodeDownloads,
      params: { inferenceNodeId: inferenceNodes[0]!.inference_node_id },
    }
  }
  return { name: RouteNames.Downloads }
}

function formatLicenseTag(expression: string): string {
  return expression.startsWith('LicenseRef-') ? 'Custom' : expression
}

function openDefinitionPage(config: DeployProfile) {
  const route = definitionRoute(config)
  if (route !== null) void router.push(route)
}

/** Show definition opens the profile's overview on its own page; a profile listed
 * without its model catalog cannot be addressed, so it offers no link. */
function definitionRoute(config: DeployProfile) {
  if (!config.model_catalog_id) return null
  return deployProfileRoute(config.model_catalog_id, config.deploy_profile_path)
}

// Whether a model catalog has a newer revision: checked in the background each time
// the page opens, offered as "Update catalogs" in the header menu; "Check for updates"
// there asks again on request. Updating reloads
// the profiles, since the update changes them.
const {
  catalogsWithUpdate,
  checking: catalogUpdatesChecking,
  applying: catalogUpdatesApplying,
  applyUnavailableReason: applyCatalogUpdatesUnavailableReason,
  checkedAgo: catalogUpdatesCheckedAgo,
  applyUpdates: applyCatalogUpdates,
  checkUnavailableReason: checkCatalogUpdatesUnavailableReason,
  checkNow: checkCatalogUpdates,
} = useModelCatalogUpdates(() => fetchConfigs())

// --- The filters live in the address (?search=, ?modality=, ?maturity=, ?gpus=,
// ?hardware=, ?license=, ?view=, ?catalog= with model catalog ids), so a filtered list can be linked and the
// browser's back button restores it. The last filters are also kept for this browser
// tab: opening the page again without any of them in the address restores them.
// `?search=` is what other pages link with (a deploy profile path, an inference node).
const FILTERS_STORAGE_KEY = 'models-page-filters'
const FILTER_QUERY_KEYS = ['search', 'modality', 'maturity', 'gpus', 'hardware', 'license', 'view', 'catalog'] as const
const MATURITY_VALUES = new Set(['stable', 'experimental', 'unsupported', 'deprecated'])

const filtersQuery = computed<Record<string, string>>(() => {
  const query: Record<string, string> = {}
  if (searchQuery.value !== '') query.search = searchQuery.value
  if (selectedModalities.value.size > 0) query.modality = [...selectedModalities.value].sort((left, right) => left.localeCompare(right)).join(',')
  query.maturity = selectedMaturity.value === '' ? 'all' : selectedMaturity.value
  if (selectedGpuCounts.value !== null) {
    query.gpus = [...selectedGpuCounts.value].sort((first, second) => first - second).join(',')
  }
  if (selectedHardwareProductIds.value !== null) {
    query.hardware = [...selectedHardwareProductIds.value].sort((left, right) => left.localeCompare(right)).join(',')
  }
  if (selectedLicense.value !== '') query.license = selectedLicense.value
  if (viewMode.value === 'list') query.view = 'list'
  if (selectedCatalogIds.value !== null) query.catalog = [...selectedCatalogIds.value].sort((left, right) => left.localeCompare(right)).join(',')
  return query
})

function queryText(value: LocationQuery[string] | undefined): string | undefined {
  const first = Array.isArray(value) ? value[0] : value
  return typeof first === 'string' ? first : undefined
}

function queryList(value: LocationQuery[string] | undefined): string[] | null {
  const text = queryText(value)
  if (text === undefined) return null
  return text.split(',').filter((part) => part !== '')
}

function hasFilterQuery(query: LocationQuery | Record<string, string>): boolean {
  return FILTER_QUERY_KEYS.some((key) => key in query)
}

function sameFilters(query: LocationQuery): boolean {
  const wanted = filtersQuery.value
  return FILTER_QUERY_KEYS.every((key) => queryText(query[key]) === wanted[key])
}

/** Set every filter from an address query; a filter it does not name takes its default. */
function applyFiltersQuery(query: LocationQuery | Record<string, string>): void {
  const routeQuery = query as LocationQuery
  searchQuery.value = queryText(routeQuery.search) ?? ''
  selectedModalities.value = new Set(
    (queryList(routeQuery.modality) ?? []).filter((modality) => modality in MODALITY_LABELS),
  )
  const maturity = queryText(routeQuery.maturity)
  selectedMaturity.value = maturity === 'all' ? '' : maturity !== undefined && MATURITY_VALUES.has(maturity) ? maturity : DEFAULT_MATURITY
  const gpuCounts = queryList(routeQuery.gpus)
  selectedGpuCounts.value = gpuCounts === null
    ? (filterOptions.value === null ? null : new Set(filterOptions.value.gpu_counts_that_fit_an_inference_node))
    : new Set(gpuCounts.map(Number).filter((count) => Number.isInteger(count) && count >= 0))
  const hardwareProductIds = queryList(routeQuery.hardware)
  selectedHardwareProductIds.value = hardwareProductIds === null
    ? (filterOptions.value === null ? null : new Set(filterOptions.value.hardware_product_ids_on_inference_nodes))
    : new Set(hardwareProductIds)
  selectedLicense.value = queryText(routeQuery.license) ?? ''
  viewMode.value = queryText(routeQuery.view) === 'list' ? 'list' : 'grid'
  const catalogIds = queryList(routeQuery.catalog)
  selectedCatalogIds.value = catalogIds === null
    ? (filterOptions.value === null ? null : new Set(filterOptions.value.official_deployment_catalog_ids))
    : new Set(catalogIds)
}

function storedFilters(): Record<string, string> | null {
  const stored = sessionStorage.getItem(FILTERS_STORAGE_KEY)
  if (stored === null) return null
  try {
    const parsed: unknown = JSON.parse(stored)
    if (parsed === null || typeof parsed !== 'object' || Array.isArray(parsed)) return null
    return Object.fromEntries(
      Object.entries(parsed).filter((entry): entry is [string, string] => typeof entry[1] === 'string'),
    )
  } catch (parseError: unknown) {
    // A value this page did not write: the filters start from their defaults instead.
    console.warn(`The Models page's saved filters could not be read and are ignored: ${String(parseError)}`)
    return null
  }
}

// Whether this page is the one shown: a kept-alive page out of view must not rewrite
// the address of the page that is.
const pageActive = ref(false)

/** Restore the filters on entry: the address's when it names any, else this tab's last. */
function restoreFilters(): void {
  const stored = storedFilters()
  if (!hasFilterQuery(currentRoute.query) && stored !== null && hasFilterQuery(stored)) {
    applyFiltersQuery(stored)
  } else {
    applyFiltersQuery(currentRoute.query)
  }
}

watch(filtersQuery, (query) => {
  if (!pageActive.value) return
  sessionStorage.setItem(FILTERS_STORAGE_KEY, JSON.stringify(query))
  if (sameFilters(currentRoute.query)) return
  const otherQuery = Object.fromEntries(
    Object.entries(currentRoute.query).filter(([key]) => !(FILTER_QUERY_KEYS as readonly string[]).includes(key)),
  )
  void router.replace({ path: currentRoute.path, query: { ...otherQuery, ...query } })
})

// The browser's back and forward buttons, or a link to this page while it is shown.
watch(() => currentRoute.query, (query) => {
  if (!pageActive.value || currentRoute.name !== RouteNames.Models || sameFilters(query)) return
  applyFiltersQuery(query)
})

// The page is kept alive (see App.vue KeepAlive), and onActivated also fires on its
// first mount. Every entry restores the filters and refreshes the list, so the live
// deployed and download status is current after time away.
onActivated(() => {
  pageActive.value = true
  restoreFilters()
  void fetchConfigs()
})

onDeactivated(() => {
  pageActive.value = false
})
</script>
