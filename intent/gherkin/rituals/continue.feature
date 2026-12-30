Feature: Continue Command — Resume the Edict's Own In-Flight Work
  As a Ruler
  I want :continue to resume the edict's interrupted work, or surface what the
  Ruler is being waited on for
  So that :continue means what its name has always meant

  Background:
    Given a ritual tab exists for edict 647

  # --- Rule 1: a live ritual on this edict ---

  Scenario: Resume paused ritual
    Given the ritual is paused (ChatMode = true)
    When the Ruler types ":continue"
    Then ResumeRitual is called for the channel
    And ChatMode is cleared
    And a system message says "▶ Ritual resuming..."

  Scenario: A live, not paused ritual is left alone and named
    Given a live ritual "castle-siege" is running for edict 647
    And the ritual is not paused
    And the edict is active (not sealed, not cancelled)
    When the Ruler types ":continue"
    Then a system message says "castle-siege is already running"
    And no ritual event is published

  # --- Rule 2: a pending Ruler gate or an awaited seal ---

  Scenario: A pending gate is surfaced, named, left open and answerable
    Given a pending Ruler gate "Pick an approach" on edict 647
    And the ritual is not paused
    And the edict is active (not sealed, not cancelled)
    When the Ruler types ":continue"
    Then a system message says "Pick an approach"
    And no ritual event is published
    And the gate "Pick an approach" is still pending and answerable

  Scenario: An edict awaiting the Ruler's seal is surfaced
    Given the edict awaits the Ruler's seal
    And the ritual is not paused
    And the edict is active (not sealed, not cancelled)
    When the Ruler types ":continue"
    Then a system message says "awaits the Ruler's seal"
    And no ritual event is published

  # --- Rule 3: an interrupted execution of the edict's own ritual ---

  Scenario: Resume castle-siege at its incomplete step
    Given the edict's most recent execution is "castle-siege" in state "parked" with first incomplete step 1
    And the ritual is not paused
    And the edict is active (not sealed, not cancelled)
    When the Ruler types ":continue"
    Then a system message says "Resuming ritual castle-siege from step 1"
    And no ritual event is published

  Scenario: A park survives a restart and produces no boot recovery prompt
    Given the edict's most recent execution is "castle-siege" in state "parked" with first incomplete step 1
    Then a parked execution is not a boot recovery candidate
    And the park is resumed in place after a restart

  Scenario: A park is not destroyed by a "Pass" answer
    Given a parked execution "castle-siege" on edict 647
    When a boot recovery answer "Pass" is delivered for that edict
    Then the execution state stays "parked"

  Scenario: The park gesture works between steps and a repeat press is a no-op
    Given a ritual tab exists for edict 647
    And the edict has a live execution "castle-siege" between steps
    When the Ruler presses CTRL-C on the ritual tab
    Then the edict's ritual is parked
    And pressing CTRL-C again leaves it parked and never aborts

  Scenario: A gate-less stopped execution resumes at its incomplete step
    Given the edict's most recent execution is "swift-strike" in state "stopped" with first incomplete step 1
    And the ritual is not paused
    And the edict is active (not sealed, not cancelled)
    When the Ruler types ":continue"
    Then a system message says "Resuming ritual swift-strike from step 1"
    And no ritual event is published

  Scenario: An aborted execution raises the recovery gate and enacts nothing
    Given the edict's most recent execution is "swift-strike" in state "aborted" with first incomplete step 1
    And the ritual is not paused
    And the edict is active (not sealed, not cancelled)
    When the Ruler types ":continue"
    Then a system message says "Ruler must decide"
    And no ritual event is published

  Scenario: :continue on an aborted execution reuses an already-pending recovery gate
    Given a pending recovery gate already exists for an aborted execution "swift-strike"
    And the ritual is not paused
    And the edict is active (not sealed, not cancelled)
    When the Ruler types ":continue"
    Then a system message says "What should we do?"
    And no duplicate recovery gate is created
    And no ritual event is published

  Scenario: Answering a recovery gate applies the decision to the execution and never reaches the Secretary
    Given an aborted execution "swift-strike" with a pending recovery gate answered "Pass"
    When the recovery gate answer is delivered
    Then the execution state becomes "dismissed"
    And the answer is never forwarded to the Secretary

  # --- Rule 4: nothing else matched — a fresh swift-strike ---

  Scenario: Enact swift-strike when nothing else matched
    Given the ritual is not paused
    And the edict is active (not sealed, not cancelled)
    When the Ruler types ":continue"
    Then EventRitualEnacted is published with ritual "swift-strike" for edict 647

  # --- Edge cases ---

  Scenario: Warn on sealed edict
    Given the ritual is not paused
    And the edict has the Ruler's seal
    When the Ruler types ":continue"
    Then a toast warning says "Edict 647 is already sealed"
    And no ritual event is published

  Scenario: Warn on cancelled edict
    Given the ritual is not paused
    And the edict is cancelled
    When the Ruler types ":continue"
    Then a toast warning says "Edict 647 is cancelled"
    And no ritual event is published

  Scenario: Warn on non-existent edict
    Given the ritual is not paused
    And the edict 999 does not exist
    When the Ruler types ":continue"
    Then a toast error says "Edict 999 not found"
    And no ritual event is published

  Scenario: Warn on non-ritual tab
    Given the active tab is not a ritual tab
    When the Ruler types ":continue"
    Then a toast warning says ":continue only works on a ritual tab"

  Scenario: Warn when court is not active
    Given the court is not active
    And the ritual is paused (ChatMode = true)
    When the Ruler types ":continue"
    Then a toast error says "Court not active"
