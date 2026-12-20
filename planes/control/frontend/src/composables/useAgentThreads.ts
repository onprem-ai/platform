/**
 * The DevOps agent's conversations: the signed-in account's own threads, as the control
 * plane stores them (/api/v1/devops-agent/threads/...).
 *
 * Shared by AgentThreadList (the panel), AgentPage (opens the latest thread) and
 * AgentChat (reads one thread), so the routes and the shapes live in one place.
 */

import axios from 'axios'

export const THREADS_PATH = '/api/v1/devops-agent/threads'

export interface AgentThreadInfo {
  devops_agent_thread_id: string
  /** The short name generated after the first answer; null until then. */
  title: string | null
  created_at: string
  last_activity_at: string
  message_count: number
  /** Whether a run of the conversation is in progress. */
  running: boolean
}

export interface AgentToolCallInfo {
  tool_call_id: string
  tool_name: string
  /** The arguments as the model wrote them: an object, or the text when it was not one. */
  arguments: Record<string, unknown> | string
}

export interface AgentThreadMessage {
  position: number
  /** 'compaction_summary': the summary the agent reads instead of earlier answers and
   * tool results; its content is the summary. */
  role: 'user' | 'assistant' | 'tool' | 'compaction_summary'
  content: string
  created_at: string
  stopped_by_operator: boolean
  tool_calls: AgentToolCallInfo[]
  tool_call_id: string | null
  tool_name: string | null
  /** On a 'compaction_summary' only: the position of the oldest earlier message the
   * agent still reads in full (its own position when it reads none). */
  first_kept_position: number | null
}

export interface AgentThreadDetail {
  thread: AgentThreadInfo
  messages: AgentThreadMessage[]
}

export function useAgentThreads() {
  /** The account's threads, the most recently active first (the control plane orders them). */
  async function fetchThreads(): Promise<AgentThreadInfo[]> {
    const response = await axios.get<{ threads: AgentThreadInfo[] }>(`${THREADS_PATH}/list`)
    return response.data.threads
  }

  async function fetchThread(threadId: string): Promise<AgentThreadDetail> {
    const response = await axios.post<AgentThreadDetail>(`${THREADS_PATH}/get`, {
      devops_agent_thread_id: threadId,
    })
    return response.data
  }

  /** Deletes the thread; answers the remaining threads. */
  async function deleteThread(threadId: string): Promise<AgentThreadInfo[]> {
    const response = await axios.post<{ threads: AgentThreadInfo[] }>(`${THREADS_PATH}/delete`, {
      devops_agent_thread_id: threadId,
    })
    return response.data.threads
  }

  return { fetchThreads, fetchThread, deleteThread }
}
